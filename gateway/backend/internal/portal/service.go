// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/certissue"
	"op-ai-gateway/internal/netbird"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/theme"
	"op-ai-gateway/internal/ttlcache"
	"op-ai-gateway/internal/usage"
	"op-ai-gateway/internal/vendorauth"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Code* constants are the API error codes of the like-named sentinels below,
// exported so the gateway's error mapper/handlers (internal/gateway package)
// can share the exact value instead of re-hardcoding a copy that could drift
// from the sentinel's own .Error() string.
const (
	CodeTokenNotFound   = "portal.token_not_found"
	CodeServerNotFound  = "server.not_found"
	CodeServiceNotFound = "service.not_found"
	// CodeVendorAccountNotFound is ErrVendorAccountNotFound's API error code,
	// exported so internal/gateway/portal_vendor_account_endpoints.go shares the
	// exact value instead of re-hardcoding it.
	CodeVendorAccountNotFound = "vendor_account.not_found"
	// CodeVendorGroupNotFound is ErrVendorGroupNotFound's API error code.
	CodeVendorGroupNotFound = "vendor_account_group.not_found"
)

var (
	ErrTokenNameRequired         = errors.New("portal.token_name_required")
	ErrTokenScopeInvalid         = errors.New("portal.token_scope_invalid")
	ErrTokenScopeForbidden       = errors.New("portal.token_scope_forbidden")
	ErrTokenRequired             = errors.New("portal.token_required")
	ErrTokenForbidden            = errors.New("portal.token_forbidden")
	ErrTokenNameConflict         = errors.New("portal.token_name_conflict")
	ErrTokenNotFound             = errors.New(CodeTokenNotFound)
	ErrTokenStatusInvalid        = errors.New("portal.token_status_invalid")
	ErrTokenModelOverrideInvalid = errors.New("portal.token_model_override_invalid")
	// ErrTokenVendorAccessInvalid: a token's vendor-account access policy names an
	// account the owner does not own (or that does not exist), repeats an account,
	// or carries an override prefix that fails normalizeVendorAccountModelPrefix.
	ErrTokenVendorAccessInvalid = errors.New("portal.token_vendor_access_invalid")
	// ErrTokenVendorAccessConflict: with all=false, two of the selected accounts
	// would advertise the same public model name under their effective prefixes.
	ErrTokenVendorAccessConflict = errors.New("portal.token_vendor_access_conflict")
	// ErrTokenClaudeCodeUsageDisplayRequiresRotation: an update asked to change
	// claude_code_usage_display. The flag shapes the token's secret, so it
	// changes only through rotation (a PATCH with the stored value is a no-op).
	ErrTokenClaudeCodeUsageDisplayRequiresRotation = errors.New("portal.token_claude_code_usage_display_requires_rotation")
	ErrTokenNotDeletable                           = errors.New("token.not_deletable")

	// Vendor account groups (spec 2026-11-24). The not-found answer is the same for a
	// stranger's group and an unknown id. The member, prefix and threshold failures
	// are all validation errors (400).
	ErrVendorGroupNotFound             = errors.New(CodeVendorGroupNotFound)
	ErrVendorGroupForbidden            = errors.New("vendor_account_group.forbidden")
	ErrVendorGroupNameRequired         = errors.New("vendor_account_group.name_required")
	ErrVendorGroupVendorInvalid        = errors.New("vendor_account_group.vendor_invalid")
	ErrVendorGroupModelPrefixInvalid   = errors.New("vendor_account_group.model_prefix_invalid")
	ErrVendorGroupStatusInvalid        = errors.New("vendor_account_group.status_invalid")
	ErrVendorGroupThresholdInvalid     = errors.New("vendor_account_group.threshold_invalid")
	ErrVendorGroupMemberVendorMismatch = errors.New("vendor_account_group.member_vendor_mismatch")
	ErrVendorGroupMemberUnreachable    = errors.New("vendor_account_group.member_unreachable")
	ErrVendorGroupMemberDuplicate      = errors.New("vendor_account_group.member_duplicate")
	ErrVendorGroupPrefixConflict       = errors.New("vendor_account_group.prefix_conflict")

	ErrServerNotFound  = errors.New(CodeServerNotFound)
	ErrServerForbidden = errors.New("server.forbidden")
	// ErrServerRoleRightMissing is returned when the caller can see a server
	// (they manage at least one of its roles) but lacks the right of another
	// role the server carries for an infrastructure action (HTTP 403). A caller
	// who manages none of the server's roles gets ErrServerNotFound instead, so
	// nothing leaks.
	ErrServerRoleRightMissing = errors.New("server.role_right_missing")
	// ErrServerRoleInUse refuses removing the ai role from a server that still
	// has applications, or the storage role from a server that is the source
	// of a queued or running storage job (HTTP 409): delete the applications,
	// or let the jobs finish or cancel them, first.
	ErrServerRoleInUse      = errors.New("server.role_in_use")
	ErrServerNameRequired   = errors.New("server.name_required")
	ErrServerDomainRequired = errors.New("server.domain_required")
	ErrServerStatusInvalid  = errors.New("server.status_invalid")
	ErrServerOwnerInvalid   = errors.New("server.owner_invalid")
	// ErrServerAgentPresenceTimeoutInvalid rejects a negative per-server
	// agent_presence_timeout_seconds override (0 = follow the system default).
	ErrServerAgentPresenceTimeoutInvalid = errors.New("server.agent_presence_timeout_invalid")
	// ErrServerEnergyConfigInvalid rejects a negative value for any of the four
	// per-server energy-config fields (estimated_watts/idle_watts/price_per_kwh/pue —
	// 0 = unset / use default).
	ErrServerEnergyConfigInvalid = errors.New("server.energy_config_invalid")

	// Admin-group linkage (server WRITE path, Phase B, spec 2026-08-10).
	// ErrServerAdminGroupRequired: the (post-dedup) admin_group_ids set is
	// empty -- every server, regardless of the creating/editing principal's
	// scope, must be linked to at least one admin-tier group.
	// ErrServerAdminGroupInvalid: an id does not resolve to an existing
	// ADMIN-tier group, or (for a non-system principal) is not one the
	// principal may manage servers through (serverManageGroupIDs).
	// ErrServerAdminGroupParentMismatch: the chosen groups do not all share
	// ONE parent (system-tier) group, or (system-scope only) contradict an
	// explicitly-supplied SystemGroupID cross-check.
	ErrServerAdminGroupRequired       = errors.New("server.admin_group_required")
	ErrServerAdminGroupInvalid        = errors.New("server.admin_group_invalid")
	ErrServerAdminGroupParentMismatch = errors.New("server.admin_group_parent_mismatch")

	// NetBird sentinels. ModuleDisabled = the module is off / not configured;
	// NotEnabled = the target server is not a NetBird server; NotConfigured is the
	// TestNetbird "no config" case.
	ErrNetbirdModuleDisabled = errors.New("netbird.module_disabled")
	ErrNetbirdNotConfigured  = errors.New("netbird.not_configured")
	ErrNetbirdPeerInUse      = errors.New("netbird.peer_in_use")
	// ErrNetbirdPeerNotManaged blocks a key regenerate on a server whose existing
	// peer is NOT gateway-managed (a manually-linked / externally-used peer) — so
	// the proactive delete-on-regenerate can never delete a foreign peer.
	ErrNetbirdPeerNotManaged = errors.New("netbird.peer_not_managed")
	// ErrNetbirdKeyFileNotConfigured is returned by EnrollGatewaySidecar when no
	// shared-volume key file is configured (OP_AI_GATEWAY_NETBIRD_KEY_FILE unset) —
	// the autonomous sidecar-enroll feature is off. Mapped to a 409 at the handler.
	ErrNetbirdKeyFileNotConfigured = errors.New("netbird.key_file_not_configured")

	ErrPreferenceKeyRequired = errors.New("portal.preference_key_required")

	// Service Accounts (Phase 1). ErrServiceNotFound covers both "no such
	// service" AND "principal is not authorized to see it" (no existence
	// leak, mirrors ErrServerNotFound) — including a token that does not
	// belong to the addressed service (no cross-service leak either).
	// ErrServiceForbidden is CreateService's admin-only gate.
	// ErrServiceValidation covers every request-shape/reference problem
	// (blank/duplicate name or delegate, unknown delegate user id, unknown
	// allowlist model, half-filled rows) — one generic 400-mapped sentinel,
	// mirroring the single ErrTokenModelOverrideInvalid used for the
	// analogous token-override validation.
	ErrServiceNotFound   = errors.New(CodeServiceNotFound)
	ErrServiceForbidden  = errors.New("service.forbidden")
	ErrServiceValidation = errors.New("service.validation_failed")

	// Vendor accounts ("Anbieter"): per-user external AI vendor accounts.
	// ErrVendorAccountNotFound covers both "no such account" AND "principal does
	// not own it" (no existence leak, mirrors ErrServerNotFound).
	// ErrVendorAccountForbidden (403) has two uses. It is the create gate for a
	// principal that is not a real user (no UserID to own the account). And it is
	// authorizeVendorAccountCredential's answer to a CM of a `shared` account: they
	// can see and operate the account, so a credential operation is forbidden, not
	// "not found". Both write gates also answer it to a MEMBER of a shared account
	// (one that reaches it through a resource group), who can read it. It is NEVER
	// returned to a principal who cannot see the account (that is
	// ErrVendorAccountNotFound, so a stranger learns nothing).
	// ErrVendorAccountAPIKeyNotAllowed rejects an api_key on a subscription
	// account, whose only credential is the OAuth token set.
	// ErrVendorAccountAPIKeyInvalid rejects a whitespace-only api_key on update:
	// only an explicit "" clears a key, so a blank value is a paste slip, not
	// an instruction.
	ErrVendorAccountNotFound         = errors.New(CodeVendorAccountNotFound)
	ErrVendorAccountForbidden        = errors.New("vendor_account.forbidden")
	ErrVendorAccountNameRequired     = errors.New("vendor_account.name_required")
	ErrVendorAccountVendorInvalid    = errors.New("vendor_account.vendor_invalid")
	ErrVendorAccountAuthTypeInvalid  = errors.New("vendor_account.auth_type_invalid")
	ErrVendorAccountStatusInvalid    = errors.New("vendor_account.status_invalid")
	ErrVendorAccountAPIKeyNotAllowed = errors.New("vendor_account.api_key_not_allowed")
	ErrVendorAccountAPIKeyInvalid    = errors.New("vendor_account.api_key_invalid")

	// ErrVendorAccountModelPrefixInvalid rejects a model prefix that is too long,
	// holds "..", or holds anything but ASCII letters, digits and - _ . ~ : / @ +
	// (the URL-path-safe characters of a model id).
	ErrVendorAccountModelPrefixInvalid = errors.New("vendor_account.model_prefix_invalid")

	// ErrVendorAccountBaseURLRequired rejects a Custom OpenAI-compatible account
	// created without a base url (the named presets default theirs).
	// ErrVendorAccountBaseURLInvalid rejects a base url that is not an https URL
	// with a host, or that carries userinfo, a query or a fragment.
	ErrVendorAccountBaseURLRequired = errors.New("vendor_account.base_url_required")
	ErrVendorAccountBaseURLInvalid  = errors.New("vendor_account.base_url_invalid")

	// ErrVendorAccountFieldImmutable rejects an update that tries to change a
	// create-only field: base_url (the upstream root the sealed credential is sent
	// to) or auth_type. Changing either would re-aim the stored credential, so the
	// PATCH refuses any attempt to change them, for everyone, owner included (a value
	// equal to the stored one is no attempt).
	ErrVendorAccountFieldImmutable = errors.New("vendor_account.field_immutable")

	// ErrVendorAccountsDisabled is the vendor-accounts MASTER flag guard
	// (system setting vendor_accounts_enabled, off by default): every
	// vendor-account service method returns it, before doing anything, while
	// the flag is off. Mirrors ErrNetbirdModuleDisabled; mapped to a 409.
	ErrVendorAccountsDisabled = errors.New("vendor_accounts.module_disabled")

	// ErrVendorSubscriptionsDisabled refuses creating or connecting a
	// SUBSCRIPTION vendor account while the vendor_subscriptions_enabled setting
	// (on by default) is off. api_key accounts are never affected. Mapped to a 409.
	ErrVendorSubscriptionsDisabled = errors.New("vendor_accounts.subscriptions_disabled")

	// Sharing (spec 2026-10-15 sections 6, 7, 11 and 13).
	// ErrVendorAccountSharingDisabled is the SHARING master guard (system setting
	// vendor_account_sharing_enabled, off by default): the share-level methods, and the
	// management-group and resource-group methods after them, return it before doing
	// anything while the flag is off. Mapped to a 409, like ErrVendorAccountsDisabled.
	// ErrVendorSubscriptionSharingDisabled refuses RAISING a subscription account while
	// vendor_subscription_sharing_enabled (subordinate to the master) is off. A 409.
	// ErrVendorAccountSubscriptionShareCapped: a subscription account is raised to
	// `shared` at most, never `full` (its OAuth credential stays owner-only). A 400.
	// ErrVendorAccountShareLevelInvalid: the requested level is not none, shared or
	// full. ErrVendorAccountShareLevelUnchanged: the request does not move the level in
	// the direction asked for (a raise to a level at or below the stored one, a lower to
	// one at or above it). Both 400.
	// ErrVendorAccountAdminGroupRequired / Invalid / ParentMismatch are the management-
	// group set's three failures (the vendor-account counterparts of the
	// ErrServerAdminGroup* trio): no group at all, a group that is not an existing
	// admin-tier group the caller may name, groups under different parents. All 400.
	// ErrVendorAccountRootMismatch: groups whose parent differs from the account's
	// retained containment root (immutable while the account stays shared/full). A 400.
	// ErrVendorAccountNotShared: the request needs a shared account (management groups
	// can only be assigned to one that is `shared` or `full`) and the account is not
	// one. Asked of the owner only, after the 404/403 gate. A 400.
	ErrVendorAccountSharingDisabled         = errors.New("vendor_accounts.sharing_disabled")
	ErrVendorSubscriptionSharingDisabled    = errors.New("vendor_accounts.subscription_sharing_disabled")
	ErrVendorAccountSubscriptionShareCapped = errors.New("vendor_account.subscription_share_capped")
	ErrVendorAccountShareLevelInvalid       = errors.New("vendor_account.share_level_invalid")
	ErrVendorAccountShareLevelUnchanged     = errors.New("vendor_account.share_level_unchanged")
	// ErrVendorAccountShareUsageEnabledRequired: a PUT .../share-usage body without
	// `enabled` (a 400, answered after the 404/403 gate; nothing is written).
	ErrVendorAccountShareUsageEnabledRequired = errors.New("vendor_account.share_usage_enabled_required")
	// ErrVendorAccountDecisionEmulationEnabledRequired: a PUT .../decision-emulation
	// body without `enabled` (a 400, answered after the 404/403 gate).
	ErrVendorAccountDecisionEmulationEnabledRequired = errors.New("vendor_account.decision_emulation_enabled_required")
	// ErrVendorAccountDecisionEmulationUnsupported: the account is not an OpenAI
	// subscription account (a 409; nothing is written).
	ErrVendorAccountDecisionEmulationUnsupported = errors.New("vendor_account.decision_emulation_unsupported")
	ErrVendorAccountAdminGroupRequired           = errors.New("vendor_account.admin_group_required")
	ErrVendorAccountAdminGroupInvalid            = errors.New("vendor_account.admin_group_invalid")
	ErrVendorAccountAdminGroupParentMismatch     = errors.New("vendor_account.admin_group_parent_mismatch")
	ErrVendorAccountRootMismatch                 = errors.New("vendor_account.root_mismatch")
	ErrVendorAccountNotShared                    = errors.New("vendor_account.not_shared")

	// Subscription connect (the OAuth code-paste flow and the token import).
	// ErrVendorAccountNotSubscription: connect operates on an auth_type
	// subscription account only (the auth type is immutable, so an api_key account
	// can never become one).
	// ErrVendorAccountConnectTokenRequired: an import without an access token.
	// ErrVendorAccountConnectCodeRequired: a complete whose pasted value carries
	// no authorization code.
	// ErrVendorAccountConnectState: nothing to complete -- no connect was begun,
	// it expired, or the pasted state is not the one issued by begin.
	// ErrVendorAccountConnectRejected: the vendor refused the pasted code (a typo,
	// an already-used or expired code). Deliberately NOT mapped to a 401: the
	// portal treats a 401 from this API as an expired session.
	// ErrVendorAccountConnectUpstream: the vendor could not be reached or
	// answered with something unusable (a 5xx, a malformed reply).
	// ErrVendorAccountConnectKeyRequired: the token set cannot be sealed -- a
	// disk-backed store with no encryption key (wraps capture.ErrKeyRequired).
	ErrVendorAccountNotSubscription      = errors.New("vendor_account.not_subscription")
	ErrVendorAccountConnectTokenRequired = errors.New("vendor_account.connect_token_required")
	ErrVendorAccountConnectCodeRequired  = errors.New("vendor_account.connect_code_required")
	ErrVendorAccountConnectState         = errors.New("vendor_account.connect_state")
	ErrVendorAccountConnectRejected      = errors.New("vendor_account.connect_rejected")
	ErrVendorAccountConnectUpstream      = errors.New("vendor_account.connect_upstream_failed")
	ErrVendorAccountConnectKeyRequired   = errors.New("vendor_account.connect_key_required")

	// ErrVendorAccountConnectInvalidCredentials: a token import whose access token
	// the vendor DEFINITIVELY rejected (the validation probe answered HTTP 401), so
	// nothing was stored. An unreachable vendor or an unexpected answer never
	// raises it: validation is fail-soft and only a clear rejection blocks.
	ErrVendorAccountConnectInvalidCredentials = errors.New("vendor_account.connect_invalid_credentials")

	// Device-code connect (the OPTIONAL Codex deviceauth flow; see
	// service_vendor_device_connect.go). It reuses the connect sentinels above for
	// a vendor refusal / upstream failure / unsealable store, and adds two of its
	// own.
	// ErrVendorAccountDeviceUnsupported: the device flow exists for OpenAI only,
	// so a begin/poll on any other vendor's subscription account is refused (a 400,
	// the subscription-account equivalent of not_subscription).
	// ErrVendorAccountDeviceConnectState: a poll with no device connect in progress
	// -- none was begun, or it outlived its TTL.
	ErrVendorAccountDeviceUnsupported  = errors.New("vendor_account.device_not_supported")
	ErrVendorAccountDeviceConnectState = errors.New("vendor_account.device_connect_state")

	// ErrVendorAccountCredentialUnreadable: the account's stored credential cannot
	// be OPENED, so the connection test has nothing to send -- the encryption key
	// is lost or was never configured, or the sealed blob no longer decrypts
	// (corrupt, or sealed under another key). A state of the account, not a bad
	// request and not a server fault; the fix is to reconnect the account. It is
	// raised on the read/check path only: sealing a credential on a keyless disk
	// store stays capture.ErrKeyRequired (api_key_key_required / connect_key_required).
	// The underlying open error stays in the chain for logs; the API response
	// carries only the fixed, token-free message of its error row.
	ErrVendorAccountCredentialUnreadable = errors.New("vendor_account.credential_unreadable")
)

// Storage mirror sentinels (service_mirror.go). Each carries its API error
// code; a wrapped one adds the offending field for logs.
var (
	// ErrMirrorNotFound is an unknown mirror source or profile addressed by
	// its id, or a server without a mirror key to rotate. A reference to an
	// unknown source or profile inside a request body is
	// ErrMirrorConfigInvalid instead.
	ErrMirrorNotFound = errors.New("mirror.not_found")
	// ErrMirrorNameTaken is a source or profile name another one holds.
	ErrMirrorNameTaken = errors.New("mirror.name_taken")
	// ErrMirrorNameInvalid is a source name outside ^[a-z0-9][a-z0-9-]{0,31}$
	// or a reserved one (v1, r, files), or a blank or overlong profile name.
	ErrMirrorNameInvalid = errors.New("mirror.name_invalid")
	// ErrMirrorTypeUnknown is a source type no mirror_serve agent reports.
	ErrMirrorTypeUnknown = errors.New("mirror.type_unknown")
	// ErrMirrorConfigInvalid is a source config, redirect host, variant
	// group, storage setting, credential env name or prefill entry that
	// fails its check, or a request body referencing a source or profile
	// that does not exist (the message names it).
	ErrMirrorConfigInvalid = errors.New("mirror.config_invalid")
	// ErrMirrorProfileConflict is a profile holding a source twice or two
	// sources of one variant group.
	ErrMirrorProfileConflict = errors.New("mirror.profile_conflict")
	// ErrMirrorProfilePrimary is a profile holding sources of a primary type
	// (its descriptor sets primary) and not exactly one of them flagged
	// primary, or a primary flag on a type whose descriptor does not set it.
	ErrMirrorProfilePrimary = errors.New("mirror.profile_primary")
	// ErrMirrorProfileTargetInvalid is a target that fails the target fields
	// of the profile's source types.
	ErrMirrorProfileTargetInvalid = errors.New("mirror.profile_target_invalid")
	// ErrMirrorSourceInUse is a delete of a source a profile or a storage
	// server references.
	ErrMirrorSourceInUse = errors.New("mirror.source_in_use")
	// ErrMirrorProfileInUse is a delete of a profile assigned to a server.
	ErrMirrorProfileInUse = errors.New("mirror.profile_in_use")
	// ErrMirrorSecretKeyRequired is a read key that cannot be sealed: a disk
	// store without an encryption key.
	ErrMirrorSecretKeyRequired = errors.New("mirror.secret_key_required")
	// ErrMirrorNotAIServer is a profile assignment on a server without the
	// ai role.
	ErrMirrorNotAIServer = errors.New("mirror.not_ai_server")
	// ErrMirrorNotStorageServer is mirror settings on a server without the
	// storage role.
	ErrMirrorNotStorageServer = errors.New("mirror.not_storage_server")
	// ErrMirrorPrefillRunning is a prefill start for a profile that already
	// has a queued, resolving or filling run.
	ErrMirrorPrefillRunning = errors.New("mirror.prefill_running")
	// ErrMirrorNoResolver is a prefill start for a profile no storage server
	// can resolve (chooseMirrorResolver).
	ErrMirrorNoResolver = errors.New("mirror.no_resolver")
)

// ChatSessionTokenID is the sentinel id of the synthetic, non-deletable
// ChatSession row prepended to ListTokens. It represents token-less session
// chat and carries the user's profile chat flags; it is never a real token, so
// DeleteToken/UpdateToken reject it.
const ChatSessionTokenID = "chat-session"

type UserReader interface {
	UserByID(ctx context.Context, id string) (store.User, error)
	ListUsers(ctx context.Context) ([]store.User, error)
}

type TokenRepository interface {
	TokensByUser(ctx context.Context, userID string) ([]store.TokenRecord, error)
	// TokensByService lists a Service Account's tokens (kind="service"),
	// newest first (Phase 1 service accounts). Satisfied by *store.SQLiteStore
	// (used for both the sqlite and postgres drivers) and *MemoryDirectory.
	TokensByService(ctx context.Context, serviceID string) ([]store.TokenRecord, error)
	// TokensByProject lists a project's assigned USER tokens, newest first
	// (owner/admin project-tokens view). Satisfied by *store.SQLiteStore
	// (both sqlite and postgres drivers) and *MemoryDirectory.
	TokensByProject(ctx context.Context, projectID string) ([]store.TokenRecord, error)
	TokenByID(ctx context.Context, id string) (store.TokenRecord, error)
	CreatePlainToken(ctx context.Context, token store.TokenRecord, secret string) error
	UpdateTokenMetadata(ctx context.Context, token store.TokenRecord) error
	DeleteToken(ctx context.Context, id string) error
	RotateTokenSecret(ctx context.Context, id, secretHash, secretPrefix string, updatedAt time.Time) error
	// RotateUserTokenSecret is RotateTokenSecret for a USER token: it also
	// writes api_tokens.claude_code_usage_display in the same write, since the
	// flag decides the shape of the secret being stored.
	RotateUserTokenSecret(ctx context.Context, id, secretHash, secretPrefix string, claudeCodeUsageDisplay bool, updatedAt time.Time) error
	// SetTokenLastUsedModel records the gateway model or group name of a token's
	// last SUCCESSFULLY routed request (the api_tokens.last_used_model column),
	// or returns store.ErrNotFound when no token has that id — including the empty
	// id. Satisfied by *store.SQLiteStore (both sqlite and postgres drivers) and
	// *MemoryDirectory. It is a member of this interface so the memory-vs-SQL
	// conformance suite exercises it across drivers, not only at the two live
	// call sites (issue #97).
	SetTokenLastUsedModel(ctx context.Context, tokenID, model string) error
}

// SystemSettingsStore persists portal-wide system settings as key/value pairs.
type SystemSettingsStore interface {
	SystemSettings(ctx context.Context) (map[string]string, error)
	SetSystemSetting(ctx context.Context, key, value string, now time.Time) error
}

// atomicSystemSettingsStore is an optional SystemSettingsStore capability:
// persist several settings in ONE atomic write. UpdateSystemSettings prefers it
// (see persistSystemSettings) so a related group of keys -- e.g. cert_enabled
// together with cert_issuer_mode -- is never observable half-applied by a
// concurrent reader such as the certificate reconcile loop, and a mid-batch
// failure rolls the whole group back instead of leaving earlier keys written.
// Both production stores implement it (asserted below); a store that does not,
// such as an error-injecting test fake, falls back to per-key writes.
type atomicSystemSettingsStore interface {
	SetSystemSettings(ctx context.Context, values map[string]string, now time.Time) error
}

var (
	_ atomicSystemSettingsStore = (*MemorySystemSettings)(nil)
	_ atomicSystemSettingsStore = (*store.SQLiteStore)(nil)
	_ PriceListStore            = (*MemorySystemSettings)(nil)
	_ PriceListStore            = (*store.SQLiteStore)(nil)
)

// UIPreferencesStore persists per-user UI preferences as opaque key/JSON-value
// pairs. It mirrors SystemSettingsStore but is scoped to a single user.
type UIPreferencesStore interface {
	UIPreferences(ctx context.Context, userID string) ([]store.UserUIPreference, error)
	SetUIPreference(ctx context.Context, userID, key, valueJSON string) error
}

// ChatStore persists per-user chat-playground conversations: plaintext title +
// timestamps and ONE opaque sealed/plain blob. The store is a dumb byte store —
// sealing/opening (with the shared capture Cipher) happens in the portal chat
// service, so the store stays agnostic to the blob's content. Satisfied by
// *store.SQLiteStore (persistent) and *store.MemoryChatStore (volatile RAM
// fallback when no encryption key is configured).
type ChatStore interface {
	CreateChat(ctx context.Context, chat store.Chat) error
	UpdateChat(ctx context.Context, chat store.Chat) error
	ChatByID(ctx context.Context, id string) (store.ChatRow, error)
	// ChatOwner returns the user_id of a chat, or store.ErrNotFound, without
	// reading the sealed document. Ownership checks that do not need the
	// content (the chat-image serving path, once per image) use it instead of
	// ChatByID.
	ChatOwner(ctx context.Context, chatID string) (userID string, err error)
	ChatsByUser(ctx context.Context, userID string) ([]store.ChatSummary, error)
	DeleteChat(ctx context.Context, id string) error

	// Binary payloads (inline images) live in their own chat_blobs rows, owned
	// by a chat and deleted with it, so the sealed document stays small.
	// PutChatBlob is deliberately not part of this interface: it is store
	// internal, used only inside SaveChatWithBlobs.

	// SaveChatWithBlobs writes the chat document, its new blobs and the
	// deletion of deleteBlobIDs (blobs of this chat the document no longer
	// references; other ids are ignored, nil/empty deletes nothing) as one
	// atomic step: either all of it persists or none of it does.
	SaveChatWithBlobs(ctx context.Context, chat store.Chat, blobs []store.ChatBlob, deleteBlobIDs []string) error
	// ChatBlobByID returns one blob row, or store.ErrNotFound. It does not
	// check which chat the caller may read from: resolve ownership first
	// (ChatBlobOwner, or ChatBlobsByIDs, which scopes by chat itself).
	ChatBlobByID(ctx context.Context, id string) (store.ChatBlob, error)
	// ChatBlobOwner returns the id of the chat a blob belongs to, or
	// store.ErrNotFound, without loading the payload.
	ChatBlobOwner(ctx context.Context, id string) (chatID string, err error)
	// ChatBlobsByIDs returns the named blobs that belong to chatID, keyed by
	// blob id. An id that is missing or owned by another chat is left out.
	ChatBlobsByIDs(ctx context.Context, chatID string, ids []string) (map[string]store.ChatBlob, error)
}

// CaptureReader reads a persisted capture blob for the detail endpoint (read
// side). Optional and fail-closed: a nil Captures disables capture detail (the
// read path nil-guards it). Decryption is handled by the Service's Cipher,
// added in P6.
type CaptureReader interface {
	Capture(ctx context.Context, usageEventID string) (store.CaptureRow, error)

	// HasCaptures resolves, for a batch of usage-event IDs, the presence
	// (secret + owner) of any stored capture. It is the store-agnostic
	// replacement for the old SQL `exists` column in usage_events Query:
	// Service.Usage calls it once per page instead of the query joining against
	// a specific captures table, so the Activity list's has_capture and
	// capture_locked flags are correct no matter which store backs Captures. An
	// empty ids does no lookup and returns an empty map; an id with no capture
	// is absent from the result.
	HasCaptures(ctx context.Context, ids []string) (map[string]store.CapturePresence, error)

	DeleteCapture(ctx context.Context, usageEventID string) error

	// SetCaptureSecret flips the secret flag on a capture. The owner-only gate
	// lives in Service.SetCaptureSecret; the store call is unconditional.
	SetCaptureSecret(ctx context.Context, usageEventID string, secret bool) error
}

// AppHealthReader exposes per-application reachability to the portal service so
// model offering can exclude applications whose reachability probe is failing,
// and the application DTO can be enriched with reachability metadata. A nil
// reader is lenient: every application is treated reachable and no enrichment
// occurs. Satisfied by *gateway.AppHealthRegistry.
type AppHealthReader interface {
	Reachable(appID string) bool
	ApplicationHealth(appID string) (reachable bool, lastCheckedAt time.Time, known bool)
}

// LoadedModelReader exposes which upstream model names are currently LOADED for
// an application on a server, so the model DTO can mark models that can be
// requested without waiting for a load/swap. A nil reader (or no data) means no
// model is marked loaded. Satisfied by *gateway.LoadedModelRegistry.
type LoadedModelReader interface {
	LoadedAppModels(appID, serverID string) []string
}

// AgentPresenceReader exposes whether a server's ServerAgent reported within a
// given (effective, per-server) window, so the server DTO can derive a live
// agent_status ("active"/"inactive"/"unconfigured"). A nil reader is treated
// as never-reporting (serverDTO falls back to "inactive"/"unconfigured" based
// on whether an agent token is configured). Satisfied by
// *gateway.AgentPresenceRegistry.
type AgentPresenceReader interface {
	ReportingWithin(serverID string, window time.Duration) bool
}

// AgentClockOffsetReader exposes each ServerAgent's clock offset: the agent's
// own time stamp on its latest telemetry sample minus the gateway's receive
// time of that sample (positive = the agent's clock runs ahead; the transit
// time reads as a small negative share). ok=false means the agent has not
// reported since the gateway started. A nil reader reports nothing.
// Satisfied by *gateway.AgentPresenceRegistry.
type AgentClockOffsetReader interface {
	ClockOffset(serverID string) (offset time.Duration, ok bool)
}

// AgentCertReportReader exposes what a server's ServerAgent last reported about the
// certificate it has INSTALLED (Phase 2 distribution), so the certificate list can
// show an "installed" state and the CA-rotation brake can tell whether a rotated
// root has propagated. ok=false means "never reported" — which every consumer must
// treat as "no claim" (fail open), NOT as "not installed". A nil reader always
// reports ok=false. Satisfied by *gateway.AgentCertReportRegistry.
type AgentCertReportReader interface {
	CertReport(serverID string) (fingerprint string, caFingerprints []string, mode string, notAfter time.Time, reportedAt time.Time, ok bool)
}

// AgentTransportReader exposes the most recent transport hop (TLS vs. plaintext)
// each ServerAgent used against the mesh listener, so the certificate list can
// render a per-server transport column. ok=false means "never observed" -- which
// consumers must render as "—", NOT as "plaintext". A nil reader always returns
// ok=false. Satisfied by *gateway.AgentTransportRegistry.
type AgentTransportReader interface {
	LatestTransport(serverID string) (transport string, at time.Time, ok bool)
}

// AgentFeatureReader exposes the feature names each server's ServerAgent
// declared in its last telemetry sample, so the runtime-config document can
// carry what only an agent with a given feature understands
// (AgentFeatureRuntimeInstances). Has is false for a server never heard from
// and for an agent that does not declare the name. Known tells the two apart:
// it is true once serverID's agent has declared its set since this gateway
// started -- an empty set included -- and false before that, and after a
// declaration that could not be read. A document that depends on a feature of
// an agent that is not Known is held rather than served as the older agent's
// (AgentRuntimeConfigDTO.AwaitsAgentFeatures). A nil reader counts every
// agent as known, without any feature. Satisfied by the gateway's
// agent-features registry.
type AgentFeatureReader interface {
	Has(serverID, feature string) bool
	Known(serverID string) bool
}

type ServiceDeps struct {
	Users          UserReader
	Tokens         TokenRepository
	Usage          usage.Store
	Routes         routing.Store
	ModelLister    provider.ModelLister
	SystemSettings SystemSettingsStore
	UIPrefs        UIPreferencesStore
	Captures       CaptureReader
	Chats          ChatStore
	Reachability   AppHealthReader
	LoadedModels   LoadedModelReader
	// AgentPresence lets serverDTO derive a live agent_status per server (see
	// AgentPresenceReader). nil = every server reads as "inactive"/"unconfigured"
	// (never "active") — the same lenient-on-absence pattern as Reachability/LoadedModels.
	AgentPresence AgentPresenceReader
	// AgentClockOffsets lets serverDTO show each agent's clock offset
	// (clock_offset_ms; see AgentClockOffsetReader). nil = always unknown.
	AgentClockOffsets AgentClockOffsetReader
	// AgentCertReports lets the certificate list + the CA-rotation propagation
	// brakes read what each ServerAgent reports as installed/durably trusted (see
	// AgentCertReportReader). nil = never reported: the existing server-leaf brake
	// remains fail-open, while the bounded gateway-leaf fleet brake waits.
	AgentCertReports AgentCertReportReader
	// AgentTransport lets the certificate list surface the last observed mesh
	// hop per server (see AgentTransportReader), and the mesh gate use the same
	// registry as its arming precondition. nil = "never observed" -- the column
	// renders "—" and the gate can never arm.
	AgentTransport AgentTransportReader
	// ProxyStatus lets the https-auto-switch reconcile read what each ServerAgent
	// reports as ACTUALLY running on its local TLS-proxy routes (see
	// ProxyRouteStatusReader). nil = never observed: the reconcile makes no
	// forward and no revert (fail-safe on absence). Satisfied by an adapter over
	// *gateway.AgentProxyStatusRegistry (see cmd/gateway).
	ProxyStatus ProxyRouteStatusReader
	// Groups is the user-groups persistence contract (Task 3). nil is only
	// tolerated by test deps literals that never call VisibleUserIDs; every real
	// driver wires it (see cmd/gateway/main.go).
	Groups GroupStore
	// GroupCache is the in-memory model-group registry the resolver reads on the
	// hot path (built + wired in cmd/gateway). The Service refreshes it after any
	// group / model-setting write. nil = unwired (refresh is a no-op).
	GroupCache GroupCache
	// Projects is the projects persistence contract (Task 3). nil is only
	// tolerated by test deps literals that never call a project method; every
	// real driver wires it (see cmd/gateway/main.go).
	Projects ProjectStore
	Cipher   *capture.Cipher
	// CertCipher seals CERTIFICATE private keys at rest (leaf keys, the ACME
	// account key, the internal CA key) and NOTHING else -- it is built from its
	// own OP_AI_GATEWAY_CERT_ENCRYPTION_KEY, deliberately independent of Cipher
	// (the capture key, which also seals the SMTP password + the NetBird admin
	// token). nil = no certificate key configured: on a disk-backed store
	// sealCertSecret then refuses (ErrCertKeyRequired) rather than write a
	// private key in plaintext, and the reconcile records that in
	// cert_last_error; there is deliberately NO fallback to Cipher.
	CertCipher *capture.Cipher
	// CertEdgeOutputDir is where the gateway writes the edge certificate for its
	// own nginx (fullchain, key, CA root); see config.Config.CertEdgeOutputDir for
	// the full semantics. Empty (the default) means the gateway cannot deliver it
	// locally -- and THAT is what unlocks the key download endpoint. Deliberately
	// a deployment property threaded from config, not an operator setting.
	CertEdgeOutputDir string
	// CertEdgeProbeTarget is the host:port of the gateway's OWN edge (nginx)
	// TLS listener ProbeEdgeTLS dials for the synthetic self-probe; see
	// config.Config.CertEdgeProbeTarget for the full semantics. Empty (the
	// default) means ProbeEdgeTLS returns ErrEdgeProbeNotConfigured --
	// deliberately a deployment property threaded from config, not an operator
	// setting, exactly like CertEdgeOutputDir above.
	CertEdgeProbeTarget string
	// NetbirdKeyFile is the absolute path (OP_AI_GATEWAY_NETBIRD_KEY_FILE) the
	// EnrollGatewaySidecar action writes the minted setup key to for a waiting
	// NetBird sidecar. Empty = the autonomous sidecar-enroll feature is off.
	NetbirdKeyFile string
	// AgentPort is the effective TCP port the agent-ingest listener binds
	// (OP_AI_GATEWAY_AGENT_ADDR's port when set, else OP_AI_GATEWAY_AGENT_PORT,
	// default 8081). The managed op-gw-agent-ingest NetBird policy opens exactly
	// this port on the gateway group so server->gateway telemetry survives
	// deny-by-default. Empty defaults to "8081" in NewService.
	AgentPort string
	// AgentBindHost is the host component of an explicitly configured
	// OP_AI_GATEWAY_AGENT_ADDR. It is kept separate from AgentPort because the
	// self-signed gateway certificate may use an explicit IP as an IP SAN; an
	// empty value means listener addressing still comes from the NetBird peer.
	AgentBindHost string
	// AgentTLSPort is the effective port a later task's separate encrypted
	// agent listener would bind (config.Config.AgentTLSPort/AgentTLSAddr,
	// resolved to an int by cmd/gateway's effectiveAgentTLSPort). Read-only
	// display data surfaced as SystemSettingsDTO.CertMeshTLSPort; the zero
	// value (an omitted test deps literal) surfaces as 0, not the documented
	// "8443" env default -- every real driver in cmd/gateway wires a resolved
	// value explicitly.
	AgentTLSPort int
	// AgentTLSSeparateDefault is the env-fallback intent for the mesh
	// listener's separate-encrypted-port topology (config.Config.
	// AgentTLSSeparate), used by Service.CertMeshTLSSeparateActive whenever
	// the cert_mesh_tls_mode system setting is unset/blank/unknown ("").
	AgentTLSSeparateDefault bool
	// NetbirdTokenRotateBeforeDaysDefault is the env-derived fallback threshold
	// (days before expiry) for NetBird token auto-rotation when the KV is unset.
	// nil = not provided (NewService uses DefaultNetbirdTokenRotateBeforeDays, 14);
	// a non-nil value is used verbatim — including an explicit 0, which disables
	// auto-rotation (config.Load already resolves unset/junk/negative to 14, so any
	// 0 reaching here is an intentional operator opt-out that must not be clamped).
	NetbirdTokenRotateBeforeDaysDefault *int
	// AgentPresenceTimeoutDefault is the env-derived fallback (seconds) for the
	// agent_presence_timeout_seconds system setting when the KV is unset/invalid
	// (config.Config.AgentPresenceTimeoutSeconds). <= 0 (including the zero
	// value, so a test/deps literal that omits it needs no special-casing) falls
	// back to DefaultAgentPresenceTimeoutSeconds (15) in NewService.
	AgentPresenceTimeoutDefault int
	// MaxChatBlobBytes is the per-blob ceiling for one chat binary payload (an
	// inline chat image stored in chat_blobs), config.Config.MaxChatBlobBytes.
	// The store is a plain byte store; this service applies the ceiling when it
	// extracts images at a run commit. <= 0 (including the zero value, so a
	// test/deps literal that omits it needs no special-casing) falls back to
	// DefaultMaxChatBlobBytes (20 MiB) in NewService.
	MaxChatBlobBytes int
	// MaxRunHistoryBytes bounds the total bytes of stored chat images one run
	// resolves into its upstream history (config.Config.MaxRunHistoryBytes): a
	// run whose history would carry more is refused. Counted per occurrence, so
	// an image referenced twice counts twice, because the request carries it
	// twice. <= 0 (including the zero value, so a test/deps literal that omits
	// it needs no special-casing) falls back to DefaultMaxRunHistoryBytes
	// (32 MiB) in NewService.
	MaxRunHistoryBytes int
	// AgentFeatures lets the runtime-config document tell an agent that runs
	// several instances of a replicable spec from one that does not (see
	// AgentFeatureReader and Service.specAsPushed). nil = no agent declares
	// anything: every document is the one an agent without runtime_instances
	// understands.
	AgentFeatures AgentFeatureReader
	// InstanceIdleFactor and InstanceIdleFloorSeconds are the factor and floor
	// a replicable runtime spec's idle timeout is derived with
	// (effectiveIdleTimeout): config.Config's InstanceIdleFactor and
	// InstanceIdleFloorSeconds. A factor that is not a positive, finite number
	// and a floor that is not positive -- the zero value included, so a
	// test/deps literal that omits them needs no special-casing -- fall back to
	// DefaultInstanceIdleFactor (5) and DefaultInstanceIdleFloorSeconds (120)
	// in NewService.
	InstanceIdleFactor       float64
	InstanceIdleFloorSeconds int
	// OnNetbirdDomainChanged, when set, is invoked (best-effort) after a NetBird
	// account dns_domain change so the caller can trigger an immediate peer→domain
	// sync pass. Nil = no trigger (the periodic sync loop is the backstop).
	OnNetbirdDomainChanged func()
	// OnCertSettingsChanged, when set, is invoked (best-effort) after a settings
	// write that actually carried a certificate field (UpdateSystemSettingsRequest.
	// touchesCert), so the caller can trigger an immediate certificate reconcile
	// pass. Nil = no trigger (the periodic cert-reconcile loop is the backstop).
	//
	// WHY this exists (field report): the operator-facing note the certificate
	// panel renders is cert_last_error, and ONLY a reconcile pass writes or clears
	// it (see setCertLastError / clearCertLastError). Nothing else does -- and
	// deliberately so: clearing it on save would claim "all fine" before anything
	// re-derived the desired set, which is exactly the lie the note exists to
	// prevent. So without this hook a CORRECTIVE settings change (e.g. switching
	// cert_issuer_mode from "acme" with no acme_email to "self_signed") leaves the
	// old note standing -- asserting the very state the operator just fixed -- for
	// up to OP_AI_GATEWAY_CERT_RECONCILE_INTERVAL_SECONDS (default 900s).
	//
	// CONTRACT for the implementation: it MUST NOT block (the settings PUT calls
	// it inline, and a reconcile pass holds certMu for its whole duration and may
	// place ACME orders taking minutes) and it MUST NOT use the request's context
	// (cancelled the moment the response is written). cmd/gateway satisfies both
	// with a non-blocking send on a buffered(1) channel the cert-reconcile loop
	// selects on -- mirroring OnNetbirdDomainChanged.
	OnCertSettingsChanged func()
	// OnCertificateIssued, when set, is invoked (best-effort, SYNCHRONOUSLY)
	// right after issueAndStore persists a freshly issued kind="server"
	// certificate, with (ServerID, the leaf Fingerprint) -- the Phase 2
	// distribution doorbell: the caller pushes a cert_update frame to that
	// server's currently-open agent WebSocket connection(s) (see
	// gateway.AgentStreamRegistry.NotifyCertUpdate), so a waiting ServerAgent
	// can fetch its new certificate immediately instead of waiting for its next
	// poll/reconnect. Nil = no push (the agent's own poll/reconnect cadence is
	// the backstop).
	//
	// CONTRACT for the implementation: it MUST NOT block, and it MUST NOT
	// perform a network write inline -- this is called from inside
	// issueAndStore, which runs while ReconcileCertificates holds certMu for
	// the WHOLE reconcile pass (and may itself be mid-ACME-order for another
	// domain at the time). cmd/gateway's implementation only marshals the
	// frame (pure CPU) and does a non-blocking channel send per open
	// connection (AgentStreamRegistry.NotifyCertUpdate) -- never a socket
	// write, mirroring the non-blocking-send contract OnCertSettingsChanged
	// above already documents.
	OnCertificateIssued func(serverID, fingerprint string)
	// OnCABundleChanged rings every connected agent after a complete newCA
	// transaction publishes a new public root bundle. It must be non-blocking;
	// the periodic agent refresh is the delivery backstop.
	OnCABundleChanged func(fingerprint string)
	// OnRuntimeConfigChanged, when set, is invoked (best-effort) after a
	// successful agent-runtime-spec CRUD write (Service.PutRuntimeSpec /
	// DeleteRuntimeSpec) with the AFFECTED server's id, so the caller can
	// push that server's current runtime config to its connected
	// ServerAgent instead of waiting for the agent's next poll. Nil = no
	// push (a later poll/reconnect is the backstop). Also settable AFTER
	// construction via Service.SetRuntimeConfigChangedHook — see that
	// method's doc for why: cmd/gateway builds the gateway Server (which
	// owns the real push) AFTER the portal Service, so this field alone
	// cannot carry it for the production wiring; ServiceDeps still exists
	// for tests that want the hook from construction.
	OnRuntimeConfigChanged func(serverID string)
	// ACMEChallenges is the HTTP-01 token store the ACME issuer publishes
	// key authorizations into (the gateway's /.well-known/acme-challenge/
	// handler serves from the same instance). nil = the acme issuer mode cannot
	// place an order (issueCertificate returns an error); the self_signed mode
	// needs no challenge store at all.
	ACMEChallenges certissue.ChallengeStore
	// VendorAnthropicEndpoints / VendorOpenAIEndpoints are the OAuth endpoints the
	// subscription connect flow (begin/complete) uses. The zero value (a deps
	// literal that omits them) means the reverse-engineered vendor defaults
	// (vendorauth.DefaultAnthropicEndpoints / DefaultOpenAIEndpoints); tests
	// inject httptest endpoints here.
	VendorAnthropicEndpoints vendorauth.Endpoints
	VendorOpenAIEndpoints    vendorauth.Endpoints
	// VendorHTTPClient performs the connect flow's token exchange. nil means a
	// client with a 30s timeout.
	VendorHTTPClient *http.Client
	// VendorValidators are the credential-validation probes the token import and
	// TestVendorAccountConnection run. A nil field means the real vendorauth
	// probe; tests inject fakes so nothing reaches a vendor over the network.
	VendorValidators VendorCredentialValidators
	// VendorDiscoverers are the model-list fetchers RefreshVendorAccountModels (and
	// the connect flows' best-effort discovery) run, plus the OpenAI subscription's
	// usage fetch that refresh runs after the models. A nil field means the real
	// vendorauth fetcher; tests inject fakes so nothing reaches a vendor over the
	// network.
	VendorDiscoverers VendorModelDiscoverers
	// VendorTokenRefresher renews a subscription account's expired access token
	// for the model discovery: it must refresh AND persist the account's token set
	// (so a re-read sees the new token) under the same per-account lock the
	// dispatch refreshes under, because a rotating refresh token is single-use and
	// two parties refreshing at once would burn it. The portal never refreshes by
	// itself. nil = no refresher: an expired token is then reported unverifiable
	// (fail-soft) instead of refreshed. The gateway's refresher belongs to the
	// gateway Server, which cmd/gateway builds AFTER this Service, so production
	// wires it through SetVendorTokenRefresher (see its doc); the dep is for a
	// caller that has one at construction (tests).
	VendorTokenRefresher VendorTokenRefresher
	// SettingsVolatile is true only when the SystemSettings store is the
	// volatile in-memory store (memory driver). It gates the plaintext SMTP
	// password fallback: a disk store without a cipher refuses to store a
	// password (ErrSMTPKeyRequired) rather than write plaintext to disk.
	SettingsVolatile bool
	Clock            func() time.Time
	SecretGenerator  func() (string, error)
	IDGenerator      func() string
	// Themes is the registry of externally supplied, deployable theme
	// definitions loaded at startup from config.Config.ThemesDir (see
	// theme.Load, called by cmd/gateway). nil (an omitted test/deps literal,
	// or a startup load error) is treated as an empty registry by NewService
	// -- callers of Service.themes-backed methods never need their own nil
	// check.
	Themes *theme.Registry
}

// certState groups the certificate/edge-cert subsystem's fields that were
// previously flat on Service (PT-1 stage 1: a pure field-regroup, no method
// extraction -- see the individual field comments below, carried verbatim
// from their prior location on Service). It is held as a single non-pointer
// field (Service.cert): Service is always used via pointer, so mu/edgeMu/
// gwDNSMu here are never copied.
type certState struct {
	// certCipher: the certificate-only cipher (see ServiceDeps.CertCipher). Read
	// ONLY by sealCertSecret/openCertSecret — never a fallback for cipher, never
	// fed by it.
	cipher *capture.Cipher
	// certEdgeOutputDir: the local-delivery directory (see
	// ServiceDeps.CertEdgeOutputDir). Empty = the gateway cannot deliver the edge
	// certificate locally.
	edgeOutputDir string
	// certEdgeProbeTarget: the host:port ProbeEdgeTLS dials (see
	// ServiceDeps.CertEdgeProbeTarget). Empty = ProbeEdgeTLS is disabled
	// (ErrEdgeProbeNotConfigured).
	edgeProbeTarget string
	// acmeChallenges is the HTTP-01 token store shared with the gateway's
	// challenge handler (see ServiceDeps.ACMEChallenges).
	acmeChallenges certissue.ChallengeStore
	// certMu serializes the certificate reconcile pass against a manual CA
	// rotation: both read-then-write the runtime-managed cert_ca_* settings, and
	// an interleaving could publish a root whose key was already replaced.
	mu sync.Mutex
	// edgeMu guards ONLY edgeWritten/edgeWriteErr below. It is a SEPARATE mutex
	// from certMu on purpose: ReconcileCertificates holds certMu for the whole
	// pass and calls DeliverEdgeCertificate from inside it (see
	// service_edge_cert.go), and sync.Mutex is not reentrant -- taking certMu
	// there would deadlock the entire certificate subsystem. edgeMu never calls
	// anything that could itself try to take certMu, so there is no lock-order
	// inversion to worry about.
	edgeMu sync.Mutex
	// edgeWritten is the UTC time of the last successful DeliverEdgeCertificate
	// write, guarded by edgeMu. Zero until the first successful delivery.
	written time.Time
	// edgeWriteErr is the last delivery failure, guarded by edgeMu; "" means the
	// last attempt (if any) succeeded. EdgeDeliveryCapable reads this to decide
	// whether the key-download fallback endpoint may be used.
	writeErr string
	// certGWDNSMu/certGWDNSVal/certGWDNSExp are the TTL cache behind
	// cachedGatewayPeerDNS (service_edge_cert.go): the proxy-config GET needs the
	// gateway peer's live NetBird DNS name, and this keeps that GET free of a
	// NetBird call in the steady state. Mirrors the gateway layer's
	// agentDNSMu/agentDNSVal/agentDNSExp, which does the same for the agent-config
	// download GET. Independent of certMu/edgeMu (it takes neither).
	gwDNSMu  sync.Mutex
	gwDNSVal string
	gwDNSExp time.Time
	// certIssuer is the seam the reconcile obtains certificates through. It is
	// bound to issueCertificate in NewService; tests substitute a stub so the
	// reconcile can be driven without a live ACME directory. It takes the whole
	// desiredCert rather than just a domain because a row may carry SEVERAL names
	// (the edge row's SAN list) and its own issuer mode depends on its kind.
	issuer func(context.Context, CertSettings, desiredCert) (certissue.Result, error)
	// onCertSettingsChanged is the best-effort hook fired after a settings write
	// that carried a certificate field, so an immediate reconcile pass can run
	// instead of waiting for the periodic loop (see ServiceDeps).
	onSettingsChanged func()
	// onCertificateIssued is the best-effort doorbell hook fired after a
	// kind="server" certificate is (re-)issued and stored, so the caller can
	// push the agent a cert_update frame instead of waiting for its poll or
	// reconnect (see ServiceDeps).
	onIssued          func(serverID, fingerprint string)
	onCABundleChanged func(fingerprint string)
}

// netbirdState groups the NetBird-subsystem's fields that were previously flat
// on Service (PT-1 stage 2: a pure field-regroup, no method extraction -- see
// the individual field comments below, carried verbatim from their prior
// location on Service). It is held as a single non-pointer field
// (Service.netbird): Service is always used via pointer, so tokenMu/policyMu
// and the WaitGroups here are never copied.
type netbirdState struct {
	keyFile string
	// onNetbirdDomainChanged is the best-effort hook fired after
	// SetNetbirdNetwork changes the account dns_domain (see ServiceDeps).
	onDomainChanged func()
	// tokenRotateBeforeDefault is the resolved (env-fallback) auto-rotation
	// threshold used by NetbirdTokenRotateBeforeDays when the KV is unset.
	tokenRotateBeforeDefault int
	// netbirdTokenMu serializes RotateNetbirdToken (manual button + the
	// auto-rotation check share it, so a create+verify+switch is never
	// interleaved with a concurrent attempt).
	tokenMu sync.Mutex
	// nextTokenRotateAttempt is the cooldown gate for auto-rotation retries;
	// guarded by netbirdTokenMu.
	nextTokenRotateAttempt time.Time
	// netbirdPolicyMu serializes NetBird access-policy reconcile calls
	// (reconcileServerPolicy / reconcileAllServerPolicies / applyDenyByDefault).
	// These are now reachable from several independent, potentially concurrent
	// triggers (application CRUD hooks, the settings-PUT background fleet
	// reconcile, the per-server linkage editor) that each list-then-write NetBird
	// policies with no server-side uniqueness guard: two overlapping reconciles
	// could both observe "no existing policy named X" and both CreatePolicy it,
	// leaving a duplicate. Serializing the read-modify-write section here removes
	// that race; each call's own NetBird HTTP round trips are still the only cost
	// (no additional cross-goroutine blocking beyond the reconcile itself).
	policyMu sync.Mutex
	// rpcPolicyWrites is when each member server's op-gw-rpc policy was last
	// written by any policy pass, kept for RPCPolicySettle; guarded by
	// policyMu (see noteRPCPolicyWritesLocked).
	rpcPolicyWrites map[string]time.Time
	// policySideEffectWG tracks the background goroutine UpdateSystemSettings
	// spawns (see applyPolicySettingsSideEffects) so tests can deterministically
	// wait for it via waitPolicySideEffects instead of racing a fire-and-forget
	// goroutine against their own assertions. Production callers never wait on
	// it — the whole point of the goroutine is to not block the settings PUT.
	policySideEffectWG sync.WaitGroup
	// netbirdResolveWG tracks the background goroutine UpdateSystemSettings
	// spawns when a NetBird token is (re)stored (see resolveStoredTokenMeta) so
	// tests can deterministically wait for it via waitNetbirdResolve instead of
	// racing a fire-and-forget goroutine against their own assertions.
	// Production callers never wait on it — the whole point of the goroutine is
	// to not block the settings PUT.
	resolveWG sync.WaitGroup
}

type Service struct {
	// priceTableWarned limits the corrupt-price-overrides warning to one log line.
	priceTableWarned atomic.Bool
	// priceLists stores the admin-loaded price list (nil: none can be stored).
	priceLists PriceListStore
	// priceCache memoises priceTable, see service_vendor_pricing.go.
	priceCache priceTableCache
	// vendorCostCaches holds the subscription cost resolver's calibrations and
	// window indexes, see vendor_cost_resolver.go. Display only.
	vendorCostCaches vendorCostCaches
	// vendorLimits holds the vendor cost limits' spend figures and limit
	// configuration (30 s, single-flight per key), see service_vendor_spend.go.
	vendorLimits vendorLimitCaches
	// vendorCooldowns is the routing limit-cooldown registry (nil: none shown).
	vendorCooldowns   *routing.VendorLimitCooldowns
	users             UserReader
	tokens            TokenRepository
	usage             usage.Store
	routes            routing.Store
	models            provider.ModelLister
	settings          SystemSettingsStore
	uiPrefs           UIPreferencesStore
	captures          CaptureReader
	chats             ChatStore
	reachability      AppHealthReader
	loadedModels      LoadedModelReader
	agentPresence     AgentPresenceReader
	agentClockOffsets AgentClockOffsetReader
	agentCertReports  AgentCertReportReader
	agentTransport    AgentTransportReader
	agentFeatures     AgentFeatureReader
	// clusterStatus reads the gateway's cluster orchestration state for a
	// head's read view (SetClusterStatusReader); nil before it is wired.
	clusterStatus ClusterStatusReader
	proxyStatus   ProxyRouteStatusReader
	groups        GroupStore
	groupCache    GroupCache
	projects      ProjectStore
	cipher        *capture.Cipher
	// cert groups the certificate/edge-cert subsystem's fields (see certState
	// above): the certificate-only cipher, edge-delivery config/state, the ACME
	// challenge store, the certMu/edgeMu/certGWDNSMu mutexes (and the state
	// each guards), the certIssuer seam, and the onCertSettingsChanged/
	// onCertificateIssued/onCABundleChanged hooks (PT-1 stage 1: field-regroup
	// only, no behavior change).
	cert          certState
	agentPort     string
	agentBindHost string
	// agentTLSPort/agentTLSSeparateDefault mirror agentPort above for the
	// separate-encrypted-agent-port feature (see ServiceDeps.AgentTLSPort/
	// AgentTLSSeparateDefault).
	agentTLSPort            int
	agentTLSSeparateDefault bool
	// netbird groups the NetBird-subsystem's fields (see netbirdState above):
	// the sidecar-enroll key-file path, the dns_domain-changed hook, the
	// token-rotation default + tokenMu/nextTokenRotateAttempt, the
	// policyMu-serialized policy-reconcile section, and the
	// policySideEffectWG/resolveWG test-sync WaitGroups (PT-1 stage 2:
	// field-regroup only, no behavior change).
	netbird netbirdState
	// agentPresenceTimeoutDefault is the resolved (env-fallback) default used by
	// AgentPresenceTimeoutSeconds when the KV is unset/invalid.
	agentPresenceTimeoutDefault int
	// maxChatBlobBytes is the resolved per-blob ceiling for one chat binary
	// payload (see ServiceDeps.MaxChatBlobBytes); always > 0 after NewService.
	maxChatBlobBytes int
	// maxRunHistoryBytes is the resolved bound on the stored-image bytes one run
	// carries (see ServiceDeps.MaxRunHistoryBytes); always > 0 after NewService.
	maxRunHistoryBytes int
	settingsVolatile   bool
	// instanceIdleFactor / instanceIdleFloorSeconds derive a replicable spec's
	// pushed idle timeout (see ServiceDeps.InstanceIdleFactor); a positive,
	// finite factor and a positive floor after NewService.
	instanceIdleFactor       float64
	instanceIdleFloorSeconds int
	// runtimeChanged is the best-effort agent-runtime-spec-write hook (see
	// ServiceDeps.OnRuntimeConfigChanged / SetRuntimeConfigChangedHook).
	// nil-safe: called only through notifyRuntimeChanged (service_runtime.go).
	runtimeChanged func(serverID string)
	// transferChanged is the transfer-document-changed hook (see
	// SetTransferDocumentChangedHook); nil-safe via transferDocumentChanged.
	transferChanged func(serverID string)
	// storage is the volatile storage-role state (service_storage_document.go).
	storage storageRuntime
	// mirror is the storage mirror's write lock and its in-memory agent
	// capabilities (service_mirror.go).
	mirror mirrorRuntime
	// benchmarkReserved answers "is a benchmark run holding this server right
	// now" (see SetBenchmarkReservationHook). nil-safe: read only through
	// serverIsBenchmarking (service_runtime.go), where nil means no.
	benchmarkReserved func(serverID string) bool
	clock             func() time.Time
	secretGenerator   func() (string, error)
	idGenerator       func() string
	// themes is the loaded external-theme registry (see ServiceDeps.Themes).
	// Always non-nil after NewService -- a nil deps.Themes is defaulted to an
	// empty *theme.Registry so every reader can call its methods unguarded.
	themes *theme.Registry
	// vendorConnect holds the subscription connect flow's endpoints, http client
	// and in-memory pending state (see vendorConnectState).
	vendorConnect vendorConnectState
	// vendorValidation holds the credential-validation probes and their bounded
	// http client (see vendorValidationState).
	vendorValidation vendorValidationState
	// vendorDiscovery holds the model-discovery fetchers and their bounded http
	// client (see vendorDiscoveryState).
	vendorDiscovery vendorDiscoveryState
	// vendorSharingFlags is the 5 s, invalidatable cache of the two sharing switches
	// the routing hot path reads (see service_vendor_sharing_flags.go). Zero value
	// ready; persistSystemSettings invalidates it.
	vendorSharingFlags ttlcache.Cache[vendorSharingFlagSet]
	// vendorModelWrites serializes the two writers of an account's model rows (a
	// discovery's replace and a prefix re-label) per account, so they cannot undo
	// each other (see accountLocks).
	vendorModelWrites accountLocks
	// vendorUsagePulls remembers when each account's usage was last pulled from the
	// vendor (in memory, zero value ready), so the on-view lazy usage refresh can
	// skip a pull that is still fresh (see vendorUsagePullTracker).
	vendorUsagePulls vendorUsagePullTracker
	// vendorAutoPulls is the traffic-coupled usage pull's single-flight set and the
	// credit-reading prune throttle (zero value ready).
	vendorAutoPulls vendorAutoPullState
	// vendorGroupPulls is the in-memory throttle of the group-triggered usage pull
	// (RequestVendorUsagePull; zero value ready).
	vendorGroupPulls vendorGroupPullState
	// vendorDeviceConnect holds the OPTIONAL device-code connect flow's in-memory
	// pending state (see vendorDeviceConnectState). It reuses vendorConnect's
	// OpenAI endpoints and http client, so it needs no wiring of its own.
	vendorDeviceConnect vendorDeviceConnectState
	// reconcileMu serializes the store-mutating critical section of
	// reconcileApplicationModels across all callers (manual sync + the
	// background model_sync probe loop, which reconciles many applications
	// concurrently). The per-server gateway-name uniqueness check is a
	// check-then-act with no backing DB constraint, so concurrent reconciles
	// would otherwise both see a name as free and both create an ACTIVE mapping,
	// silently losing conflict detection. The network ListModels call runs
	// OUTSIDE this lock, so only the fast local read+write section serializes.
	reconcileMu sync.Mutex
	// clusterWriteMu serializes the operator's runtime-spec writes
	// (writeRuntimeSpecAs) with the manual member spec writes and deletes: a
	// cluster head's save allocates member ports and claims manual member
	// specs, both check-then-act across specs, and reads the specs it claims.
	clusterWriteMu sync.Mutex
}

// waitPolicySideEffects blocks until any in-flight settings-triggered NetBird
// policy side effect (the background goroutine UpdateSystemSettings spawns when a
// policy-relevant field changes — see applyPolicySettingsSideEffects) has
// finished. A test-only synchronization point: it lets a test that also
// configures policy management via UpdateSystemSettings (e.g. the
// enableNetbirdPolicies helper) settle that background pass BEFORE seeding its
// own servers/policies, so its own subsequent assertions are not racing an
// unrelated, already-legitimate side effect of enabling the feature.
func (s *Service) waitPolicySideEffects() { s.netbird.policySideEffectWG.Wait() }

// waitNetbirdResolve blocks until any in-flight settings-triggered token-meta
// resolve (the background goroutine UpdateSystemSettings spawns when a NetBird
// token is (re)stored — see resolveStoredTokenMeta) has finished. Test-only.
func (s *Service) waitNetbirdResolve() { s.netbird.resolveWG.Wait() }

func NewService(deps ServiceDeps) *Service {
	clock := deps.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	secretGenerator := deps.SecretGenerator
	if secretGenerator == nil {
		secretGenerator = generateSecret
	}
	idGenerator := deps.IDGenerator
	if idGenerator == nil {
		idGenerator = func() string { return "tok_" + compactRandomHex(16) }
	}
	agentPort := deps.AgentPort
	if agentPort == "" {
		agentPort = "8081"
	}
	tokenRotateDefault := DefaultNetbirdTokenRotateBeforeDays
	if deps.NetbirdTokenRotateBeforeDaysDefault != nil {
		tokenRotateDefault = *deps.NetbirdTokenRotateBeforeDaysDefault
	}
	agentPresenceDefault := deps.AgentPresenceTimeoutDefault
	if agentPresenceDefault <= 0 {
		agentPresenceDefault = DefaultAgentPresenceTimeoutSeconds
	}
	maxChatBlobBytes := deps.MaxChatBlobBytes
	if maxChatBlobBytes <= 0 {
		maxChatBlobBytes = DefaultMaxChatBlobBytes
	}
	maxRunHistoryBytes := deps.MaxRunHistoryBytes
	if maxRunHistoryBytes <= 0 {
		maxRunHistoryBytes = DefaultMaxRunHistoryBytes
	}
	instanceIdleFactor, instanceIdleFloor := instanceIdleDefaults(deps.InstanceIdleFactor, deps.InstanceIdleFloorSeconds)
	themes := deps.Themes
	if themes == nil {
		themes = &theme.Registry{}
	}
	vendorAnthropic := deps.VendorAnthropicEndpoints
	if vendorAnthropic == (vendorauth.Endpoints{}) {
		vendorAnthropic = vendorauth.DefaultAnthropicEndpoints()
	}
	vendorOpenAI := deps.VendorOpenAIEndpoints
	if vendorOpenAI == (vendorauth.Endpoints{}) {
		vendorOpenAI = vendorauth.DefaultOpenAIEndpoints()
	}
	vendorClient := deps.VendorHTTPClient
	if vendorClient == nil {
		vendorClient = &http.Client{Timeout: vendorConnectHTTPTimeout}
	}
	svc := &Service{
		users:             deps.Users,
		tokens:            deps.Tokens,
		usage:             deps.Usage,
		routes:            deps.Routes,
		models:            deps.ModelLister,
		settings:          deps.SystemSettings,
		priceLists:        priceListStoreOf(deps.SystemSettings),
		uiPrefs:           deps.UIPrefs,
		captures:          deps.Captures,
		chats:             deps.Chats,
		reachability:      deps.Reachability,
		loadedModels:      deps.LoadedModels,
		agentPresence:     deps.AgentPresence,
		agentClockOffsets: deps.AgentClockOffsets,
		agentCertReports:  deps.AgentCertReports,
		agentTransport:    deps.AgentTransport,
		agentFeatures:     deps.AgentFeatures,
		proxyStatus:       deps.ProxyStatus,
		groups:            deps.Groups,
		groupCache:        deps.GroupCache,
		projects:          deps.Projects,
		cipher:            deps.Cipher,
		cert: certState{
			cipher:            deps.CertCipher,
			edgeOutputDir:     deps.CertEdgeOutputDir,
			edgeProbeTarget:   deps.CertEdgeProbeTarget,
			acmeChallenges:    deps.ACMEChallenges,
			onSettingsChanged: deps.OnCertSettingsChanged,
			onIssued:          deps.OnCertificateIssued,
			onCABundleChanged: deps.OnCABundleChanged,
		},
		netbird: netbirdState{
			keyFile:                  deps.NetbirdKeyFile,
			onDomainChanged:          deps.OnNetbirdDomainChanged,
			tokenRotateBeforeDefault: tokenRotateDefault,
		},
		vendorConnect: vendorConnectState{
			anthropic: vendorAnthropic,
			openai:    vendorOpenAI,
			client:    vendorClient,
		},
		vendorValidation:            newVendorValidationState(deps.VendorValidators),
		vendorDiscovery:             newVendorDiscoveryState(deps.VendorDiscoverers, deps.VendorTokenRefresher),
		agentPort:                   agentPort,
		agentBindHost:               deps.AgentBindHost,
		agentTLSPort:                deps.AgentTLSPort,
		agentTLSSeparateDefault:     deps.AgentTLSSeparateDefault,
		agentPresenceTimeoutDefault: agentPresenceDefault,
		maxChatBlobBytes:            maxChatBlobBytes,
		maxRunHistoryBytes:          maxRunHistoryBytes,
		instanceIdleFactor:          instanceIdleFactor,
		instanceIdleFloorSeconds:    instanceIdleFloor,
		settingsVolatile:            deps.SettingsVolatile,
		runtimeChanged:              deps.OnRuntimeConfigChanged,
		clock:                       clock,
		secretGenerator:             secretGenerator,
		idGenerator:                 idGenerator,
		themes:                      themes,
	}
	// Bound after construction so the method value carries the finished Service.
	svc.cert.issuer = svc.issueCertificate
	svc.storage.processStart = svc.clock().UTC()
	return svc
}

// SetRuntimeConfigChangedHook sets (or replaces) the best-effort callback
// invoked after a successful agent-runtime-spec write (see ServiceDeps.
// OnRuntimeConfigChanged for the exact contract). Exported as a setter,
// distinct from every other ServiceDeps-only hook, because cmd/gateway
// constructs the gateway Server -- which owns the real push implementation
// -- AFTER the portal Service; this lets main.go wire the real hook in once
// the gateway Server exists instead of restructuring construction order.
func (s *Service) SetRuntimeConfigChangedHook(fn func(serverID string)) {
	s.runtimeChanged = fn
}

// SetBenchmarkReservationHook sets (or replaces) the predicate that answers
// whether a benchmark run currently holds a server's reservation. It gates the
// launch-spec write (PutRuntimeSpec) -- see serverIsBenchmarking for why that
// write and not the others.
//
// A setter for the same reason as SetRuntimeConfigChangedHook: the
// BenchmarkRegistry belongs to the gateway Server, which cmd/gateway builds
// AFTER the portal Service. nil (a Service nobody wired it into, i.e. every
// test that does not care) means no run is holding anything, which is the
// direction that leaves existing behaviour untouched.
func (s *Service) SetBenchmarkReservationHook(fn func(serverID string) bool) {
	s.benchmarkReserved = fn
}

// SetVendorTokenRefresher sets (or replaces) the function the model discovery
// calls to renew an expired subscription token (see ServiceDeps.VendorTokenRefresher
// for its contract). nil clears it.
//
// A setter for the same reason as SetRuntimeConfigChangedHook: the real refresher
// is the gateway Server's locked token refresh, and cmd/gateway builds that Server
// AFTER the portal Service, so the Service cannot take it at construction. Call it
// once at startup, before the Service serves requests; it is not synchronised.
func (s *Service) SetVendorTokenRefresher(fn VendorTokenRefresher) {
	s.vendorDiscovery.tokenRefresher = fn
}

// SetVendorLimitCooldowns hands the service the gateway's process-local registry of
// vendor limit cooldowns, so a group's member status shows the cooldowns routing
// applies. A setter for the same reason as SetVendorTokenRefresher: the registry
// belongs to the gateway Server, built after the Service. nil (the default) shows no
// cooldowns. Call it once at startup; it is not synchronised.
func (s *Service) SetVendorLimitCooldowns(c *routing.VendorLimitCooldowns) {
	s.vendorCooldowns = c
}

type CurrentUser struct {
	ID                             string `json:"id"`
	Email                          string `json:"email"`
	DisplayName                    string `json:"display_name"`
	Role                           string `json:"role"`
	PreferredLanguage              string `json:"preferred_language"`
	TOTPEnabled                    bool   `json:"totp_enabled"`
	TOTPMode                       string `json:"totp_mode"`
	SystemAdminMode                bool   `json:"system_admin_mode"`
	SystemAdminModeExpiresAt       string `json:"system_admin_mode_expires_at"`
	SystemAdminModeRequirePassword bool   `json:"system_admin_mode_require_password"`
}

// NewCurrentUser is the SINGLE producer of the CurrentUser DTO. Both
// Service.CurrentUser (no session in scope, so the three System-Admin-mode
// fields are always zero) and the gateway's currentUserDTO (has a session,
// so it passes the real elevation state) must build the DTO through this
// constructor rather than a struct literal of their own, or the two will
// drift again (PT-6): a future CurrentUser field added to one producer and
// forgotten in the other would silently default to a zero value, which for
// the System-Admin-mode fields means silently reverting a user's session
// elevation.
//
// Params are positional (not a struct) so that adding a field here forces
// every call site to be revisited at compile time.
//
//   - totpMode: the active TOTP mode string (Service.activeTOTPMode/TOTPMode).
//   - elevated: whether the caller's session is CURRENTLY in System-Admin
//     mode. Callers with no session in scope must pass false.
//   - elevatedUntil: the session's elevation expiry. Only rendered into
//     SystemAdminModeExpiresAt when elevated is true and this is non-zero;
//     ignored otherwise (mirrors the prior inline behavior exactly).
//   - requirePassword: the system_admin_mode_require_password setting (a UI
//     hint, not an authority).
func NewCurrentUser(user store.User, totpMode string, elevated bool, elevatedUntil time.Time, requirePassword bool) CurrentUser {
	dto := CurrentUser{
		ID:                             user.ID,
		Email:                          user.Email,
		DisplayName:                    user.DisplayName,
		Role:                           user.Role,
		PreferredLanguage:              user.PreferredLanguage,
		TOTPEnabled:                    user.TOTPEnabled,
		TOTPMode:                       totpMode,
		SystemAdminMode:                elevated,
		SystemAdminModeRequirePassword: requirePassword,
	}
	if elevated && !elevatedUntil.IsZero() {
		dto.SystemAdminModeExpiresAt = elevatedUntil.UTC().Format(time.RFC3339)
	}
	return dto
}

type TokenDTO struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	SecretPrefix  string     `json:"secret_prefix"`
	SecretHash    string     `json:"-"`
	Status        string     `json:"status"`
	Scopes        []string   `json:"scopes"`
	ExpiresAt     *time.Time `json:"expires_at"`
	LastUsedAt    *time.Time `json:"last_used_at"`
	CreatedAt     time.Time  `json:"created_at"`
	ModelOverride string     `json:"model_override"`
	// ModelOverrideMap maps a requested model name -> the rule for it (takes
	// precedence over ModelOverride, which is the catch-all). Empty = none. The
	// wire shape of a row is the object {"to","offer","hide_target"}: the two
	// listing switches are part of the row, so a client that reads a token and
	// writes it back preserves them instead of silently clearing them.
	ModelOverrideMap map[string]store.ModelOverrideRule `json:"model_override_map,omitempty"`
	LogCommunication bool                               `json:"log_communication"`
	Secret           bool                               `json:"secret"`
	IsChatSession    bool                               `json:"is_chat_session"`
	Deletable        bool                               `json:"deletable"`
	// ProjectID/ProjectName is the project this token is attributed to for
	// usage attribution ("" = none). ProjectName is resolved for display and
	// is empty whenever ProjectID is empty or the project no longer exists.
	ProjectID   string `json:"project_id,omitempty"`
	ProjectName string `json:"project_name,omitempty"`
	// ServerOverride is the id of an AI-server this token forces every
	// request onto, bypassing resource-group provisioning/affinity/
	// maintenance-status ("" = no override). Self-healed on every
	// create/update against the owner's CURRENT server-manage rights — a
	// stale id the owner can no longer manage silently reads back "" rather
	// than the create/update failing. ServerOverrideForceUnreachable, when
	// true, allows the override to route even to an unhealthy/unreachable
	// server; it is always false whenever ServerOverride is "".
	ServerOverride                 string `json:"server_override,omitempty"`
	ServerOverrideForceUnreachable bool   `json:"server_override_force_unreachable,omitempty"`
	// LastUsedModel is the gateway model or group name this token last routed a
	// request to successfully. READ-ONLY over this API: it is written by the
	// inference path alone and appears on no request type. It is the unknown-
	// model redirect's first target, so a writable marker would hand a client
	// control over where its own unknown requests go.
	LastUsedModel string `json:"last_used_model,omitempty"`
	// UnknownModelRedirect turns the unknown-model redirect on: a requested
	// model this token cannot route to is served by LastUsedModel, or else by
	// UnknownModelFallback, instead of failing. UnknownModelRedirectBlocked
	// widens "unknown" from "does not exist at all" to "exists but this token
	// cannot call it". UnknownModelFallback is the model or group used when the
	// marker is empty or no longer routable. Both sub-settings are always
	// off/empty whenever UnknownModelRedirect is false.
	UnknownModelRedirect        bool   `json:"unknown_model_redirect,omitempty"`
	UnknownModelRedirectBlocked bool   `json:"unknown_model_redirect_blocked,omitempty"`
	UnknownModelFallback        string `json:"unknown_model_fallback,omitempty"`
	// VendorAccess is the token's vendor-account (Anbieter) access policy; nil is
	// the strict default (no vendor-account models).
	VendorAccess *VendorAccessDTO `json:"vendor_access,omitempty"`
	// ClaudeModelAliases opts the token into the Claude-compatible model aliases:
	// eligible local models and groups are additionally exposed under stable
	// anthropic-local-<hash> ids. Plain opt-in flag, off by default; always
	// emitted so a client reading a token and writing it back preserves it.
	ClaudeModelAliases bool `json:"claude_model_aliases"`
	// ClaudeEffortCompatibility is retired: no effect since per-model reasoning
	// levels, kept stored and returned for API compatibility. Setting it still
	// needs the management right (principalMayManageTokenSetting).
	ClaudeEffortCompatibility bool `json:"claude_effort_compatibility"`
	// DecisionsConfidenceNormalize opts the token into the gateway recomputing
	// `confidence` on /v1/decisions answers (ADR-098). Plain opt-in flag, off by
	// default and ungated like ClaudeModelAliases; always emitted so a client
	// reading a token and writing it back preserves it.
	DecisionsConfidenceNormalize bool `json:"decisions_confidence_normalize"`
	// DecisionsEmulation opts the token into /v1/decisions answered by an emulation
	// on an opted-in OpenAI subscription chat model (#380). Plain opt-in flag, off by
	// default and ungated; always emitted.
	DecisionsEmulation bool `json:"decisions_emulation"`
	// ClaudeCodeUsageDisplay reports that the token's secret carries the Claude
	// Code shape, so Claude Code shows the usage limits. Always emitted. It
	// changes only through rotation (RotateTokenRequest).
	ClaudeCodeUsageDisplay bool `json:"claude_code_usage_display"`
	// SendUsageLimits opts the token into receiving the gateway's usage-limit
	// headers in a coding client (#420). Plain opt-in flag, off by default and
	// ungated; always emitted so a client reading a token and writing it back
	// preserves it.
	SendUsageLimits bool `json:"send_usage_limits"`
	// CodexModelSwitchPrompt opts the token into the Codex CLI's model-switch
	// popup (#420). Same shape as SendUsageLimits.
	CodexModelSwitchPrompt bool `json:"codex_model_switch_prompt"`
}

// VendorAccessDTO is a token's vendor-account access policy on the wire. All
// grants every account the token's principal OWNS under its own model_prefix
// (Accounts is then ignored for those); otherwise Accounts lists the opted-in
// accounts. An account SHARED with the principal (owned by someone else) is never
// covered by All: it is used only when Accounts names it, with an optional prefix
// override (the per-account opt-in, ADR-050). Mirrors the stored
// vendor_provider_access shape (see store.DecodeVendorAccess).
//
// IncludeGroups (honored only together with All) additionally covers every active
// vendor account group the principal owns, under the group's own prefix; Groups opts
// individual own groups in, with the same optional prefix override as an account
// entry. A service owns no group, so a service token carrying either is invalid.
type VendorAccessDTO struct {
	All           bool                   `json:"all"`
	IncludeGroups bool                   `json:"include_groups,omitempty"`
	Accounts      []VendorAccessEntryDTO `json:"accounts"`
	Groups        []VendorAccessGroupDTO `json:"groups,omitempty"`
}

// VendorAccessGroupDTO opts one vendor account group in, by its id: one the
// principal owns. PrefixOverride is the one the account entries use.
type VendorAccessGroupDTO struct {
	GroupID        string             `json:"group_id"`
	PrefixOverride *PrefixOverrideDTO `json:"prefix_override,omitempty"`
}

// VendorAccessEntryDTO opts one vendor account in, by its stable account id: one
// the principal owns, or one shared with it (the id must be reachable for the
// token's principal when the policy is saved, and is re-checked on every request).
// A nil PrefixOverride (or one with Enabled=false) uses the account's own
// model_prefix.
type VendorAccessEntryDTO struct {
	AccountID      string             `json:"account_id"`
	PrefixOverride *PrefixOverrideDTO `json:"prefix_override,omitempty"`
}

// PrefixOverrideDTO replaces the account's model_prefix for this token when
// Enabled. Value "" with Enabled=true means no prefix (bare upstream model id).
type PrefixOverrideDTO struct {
	Enabled bool   `json:"enabled"`
	Value   string `json:"value"`
}

type TokenListResponse struct {
	Data []TokenDTO `json:"data"`
}

type CreateTokenRequest struct {
	Name             string                             `json:"name"`
	Scopes           []string                           `json:"scopes"`
	ExpiresAt        *time.Time                         `json:"expires_at"`
	ModelOverride    string                             `json:"model_override"`
	ModelOverrideMap map[string]store.ModelOverrideRule `json:"model_override_map"`
	LogCommunication bool                               `json:"log_communication"`
	Secret           bool                               `json:"secret"`
	// ProjectID optionally attributes the token to a project the owner is a
	// member of ("" = none). Enforced by CreateToken via isProjectMember.
	ProjectID string `json:"project_id"`
	// ServerOverride optionally forces every request on this token onto one
	// AI-server ("" = none). Self-healed (not rejected) against the owner's
	// server-manage rights — see validateServerOverride. ForceUnreachable is
	// ignored (persisted as false) whenever the resulting override is "".
	ServerOverride                 string `json:"server_override"`
	ServerOverrideForceUnreachable bool   `json:"server_override_force_unreachable"`
	// UnknownModelRedirect and its two sub-settings — see TokenDTO. There is
	// deliberately NO last_used_model here: the marker is written by the
	// inference path only. Both sub-settings are ignored (persisted off/empty)
	// whenever UnknownModelRedirect is false, and a non-empty
	// UnknownModelFallback must name a model or group this owner can route to
	// directly, else ErrTokenModelOverrideInvalid.
	UnknownModelRedirect        bool   `json:"unknown_model_redirect"`
	UnknownModelRedirectBlocked bool   `json:"unknown_model_redirect_blocked"`
	UnknownModelFallback        string `json:"unknown_model_fallback"`
	// VendorAccess optionally grants the token vendor-account models; nil (the
	// field omitted) is the strict default: no vendor-account access. Validated
	// by validateVendorAccess.
	VendorAccess *VendorAccessDTO `json:"vendor_access,omitempty"`
	// ClaudeModelAliases opts the token into the Claude-compatible model aliases
	// (see TokenDTO). Off when omitted.
	ClaudeModelAliases bool `json:"claude_model_aliases"`
	// ClaudeEffortCompatibility is retired (see TokenDTO): accepted, stored and
	// returned, but without effect.
	ClaudeEffortCompatibility bool `json:"claude_effort_compatibility"`
	// DecisionsConfidenceNormalize opts the token into recomputed decision
	// confidence (see TokenDTO). Off when omitted.
	DecisionsConfidenceNormalize bool `json:"decisions_confidence_normalize"`
	// DecisionsEmulation opts the new token into the decision emulation (see
	// TokenDTO). Off when omitted.
	DecisionsEmulation bool `json:"decisions_emulation"`
	// ClaudeCodeUsageDisplay gives the new token's secret the Claude Code shape
	// (see claudeCodeTokenSecret). Off when omitted.
	ClaudeCodeUsageDisplay bool `json:"claude_code_usage_display"`
	// SendUsageLimits opts the new token into the usage-limit headers (see
	// TokenDTO). Off when omitted.
	SendUsageLimits bool `json:"send_usage_limits"`
	// CodexModelSwitchPrompt opts the new token into the Codex CLI's
	// model-switch popup (see TokenDTO). Off when omitted.
	CodexModelSwitchPrompt bool `json:"codex_model_switch_prompt"`
}

// RotateTokenRequest is the optional body of a token rotation.
type RotateTokenRequest struct {
	// ClaudeCodeUsageDisplay: nil = keep the stored shape, a non-nil value
	// switches the token to it. Rotation is the only way to change the flag,
	// because the secret has to change with it.
	ClaudeCodeUsageDisplay *bool `json:"claude_code_usage_display,omitempty"`
}

type CreateTokenResponse struct {
	Token  TokenDTO `json:"token"`
	Secret string   `json:"secret"`
}

type UpdateTokenRequest struct {
	Name             *string                             `json:"name,omitempty"`
	Scopes           *[]string                           `json:"scopes,omitempty"`
	Status           *string                             `json:"status,omitempty"`
	ModelOverride    *string                             `json:"model_override,omitempty"`
	ModelOverrideMap *map[string]store.ModelOverrideRule `json:"model_override_map,omitempty"`
	LogCommunication *bool                               `json:"log_communication,omitempty"`
	Secret           *bool                               `json:"secret,omitempty"`
	// ProjectID: nil = keep the current project attribution, "" = clear it
	// (always allowed), a non-empty id = re-attribute (membership-checked via
	// isProjectMember, like CreateToken).
	ProjectID *string `json:"project_id,omitempty"`
	// ServerOverride: nil = keep the current value (still re-validated/
	// self-healed on this update, see UpdateToken), "" = clear it, a
	// non-empty id = replace it (self-healed via validateServerOverride, not
	// rejected). ServerOverrideForceUnreachable: nil = keep the current value.
	ServerOverride                 *string `json:"server_override,omitempty"`
	ServerOverrideForceUnreachable *bool   `json:"server_override_force_unreachable,omitempty"`
	// The three unknown-model-redirect settings: nil = keep the current value.
	// They are validated TOGETHER (see UpdateToken), because each one alone can
	// invalidate the other two. There is deliberately no last_used_model field:
	// the marker is the redirect's target, and a client able to set it would
	// choose where its own unknown requests go — it is written by the inference
	// path alone.
	UnknownModelRedirect        *bool   `json:"unknown_model_redirect,omitempty"`
	UnknownModelRedirectBlocked *bool   `json:"unknown_model_redirect_blocked,omitempty"`
	UnknownModelFallback        *string `json:"unknown_model_fallback,omitempty"`
	// VendorAccess: nil = keep the stored policy; a non-nil value REPLACES it
	// wholesale (an empty one resets to the strict default) after validation.
	VendorAccess *VendorAccessDTO `json:"vendor_access,omitempty"`
	// ClaudeModelAliases: nil = keep the stored flag, a non-nil value replaces it.
	ClaudeModelAliases *bool `json:"claude_model_aliases,omitempty"`
	// ClaudeEffortCompatibility: nil = keep the stored flag, a non-nil value
	// replaces it.
	ClaudeEffortCompatibility *bool `json:"claude_effort_compatibility,omitempty"`
	// DecisionsConfidenceNormalize: nil = keep the stored flag, a non-nil value
	// replaces it.
	DecisionsConfidenceNormalize *bool `json:"decisions_confidence_normalize,omitempty"`
	// DecisionsEmulation: nil = keep the stored flag, a non-nil value replaces it.
	DecisionsEmulation *bool `json:"decisions_emulation,omitempty"`
	// ClaudeCodeUsageDisplay: nil or equal to the stored value = no-op; a
	// different value is ErrTokenClaudeCodeUsageDisplayRequiresRotation (the
	// secret has to change with it, see RotateTokenRequest).
	ClaudeCodeUsageDisplay *bool `json:"claude_code_usage_display,omitempty"`
	// SendUsageLimits: nil = keep the stored flag, a non-nil value replaces it.
	SendUsageLimits *bool `json:"send_usage_limits,omitempty"`
	// CodexModelSwitchPrompt: nil = keep the stored flag, a non-nil value
	// replaces it.
	CodexModelSwitchPrompt *bool `json:"codex_model_switch_prompt,omitempty"`
}

type DashboardResponse struct {
	Metrics DashboardMetrics `json:"metrics"`
	Routes  []RouteDTO       `json:"routes"`
}

type DashboardMetrics struct {
	Requests24h int `json:"requests_24h"`
	Tokens24h   int `json:"tokens_24h"`
	// NonTokenRequests24h is how many of Requests24h are non-token-metered
	// rows. See usage.StatTotals.NonTokenRequests.
	NonTokenRequests24h int    `json:"non_token_requests_24h"`
	HealthyHosts        string `json:"healthy_hosts"`
	LatencyP95MS        int64  `json:"latency_p95_ms"`
}

type RouteDTO struct {
	ID       string `json:"id,omitempty"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Host     string `json:"host"`
	Status   string `json:"status"`
}

type ModelsResponse struct {
	Data []ModelDTO `json:"data"`
}

// ModelReasoningDTO is the reasoning levels a model offers: the canonical
// levels every covered mapping of the name supports (or, for a group, every
// offerable member) and the level the gateway sends when a request names none.
// Default is optional and omitted when empty: the gateway then sends no effort
// and the backend's own default applies.
type ModelReasoningDTO struct {
	Levels  []string `json:"levels"`
	Default string   `json:"default,omitempty"`
}

type ModelDTO struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"display_name"`
	Flavors     []string `json:"flavors"`
	// Loaded is true when this model is currently loaded on at least one
	// reachable application (so it can be requested without waiting for a load).
	Loaded bool `json:"loaded"`
	// LoadedOn lists the server names where this model is currently loaded
	// (empty unless Loaded). Sorted, deduped.
	LoadedOn []string `json:"loaded_on,omitempty"`
	// OfferedOnCount is how many servers currently OFFER this model (an active
	// mapping on an active + reachable application). Always ≥ the loaded count.
	OfferedOnCount int `json:"offered_on_count"`
	// LoadingOnCount is how many of those offering servers currently report their
	// managed runtime spec for this model as "starting" (the Models overview's
	// yellow "Lädt" column). Service.Models/ManageModels always leave this at its
	// zero value: only the gateway layer holds the volatile runtime-status
	// registry needed to resolve it, so it injects LoadingOnCount after the fact
	// -- exactly like ModelServerDTO's Priority/State fields (see
	// injectRuntimeModelState's doc comment in portal_model_endpoints.go).
	LoadingOnCount int `json:"loading_on_count"`
	// Visibility is the model's global visibility from model_settings
	// ("shown" | "hidden" | "locked"); "shown" when no setting row exists.
	Visibility string `json:"visibility"`
	// IsGroup marks a synthetic model that is actually a model group: its
	// members are real models and a request for it fails over across them.
	// Omitted for ordinary models.
	IsGroup bool `json:"is_group,omitempty"`
	// ContextSize is the usable context window in tokens for this model — the
	// MINIMUM known (>0) context_size across the offering mappings (conservative:
	// never overstates when servers differ). 0 = unknown (no mapping reports one).
	ContextSize int `json:"context_size"`
	// Vision is true only when EVERY offering mapping (or, for a group, every
	// offerable member) is vision-capable (AND aggregation, fail-closed): a
	// model/group is advertised as vision-capable only when it can be trusted to
	// accept image inputs no matter which offering server serves the request.
	Vision bool `json:"vision"`
	// Image is true only when EVERY offering mapping (or, for a group, every
	// offerable member) has an "image" capability row whose verdict is yes
	// (AND aggregation, fail-closed), exactly like Vision. It is INDEPENDENT
	// of Vision: Image means the model GENERATES images, Vision means it
	// ACCEPTS them, and routing.CapabilityImage's doc comment is explicit that
	// mapping one onto the other "fails far from its cause".
	Image bool `json:"image"`
	// ImageEdit is true only when EVERY offering mapping (or, for a group,
	// every offerable member) derives the image-edit capability and would be
	// served an edit (AND aggregation, fail-closed): the composer offers
	// attaching a source image to an image model only when this is set. The
	// per-mapping rule is routing.ImpliedImageEdit -- image:yes and no operator
	// image_edit:no row -- the same function the routing gate and the
	// unknown-model redirect read, so the composer never offers an edit the gate
	// would refuse. The gate is a per-candidate any-of while this is an AND, so a
	// model on one server that opted out and one that did not is served by the
	// gate but advertised false here: the safe direction.
	ImageEdit bool `json:"image_edit"`
	// Speech is true only when the speech endpoint would serve the model --
	// EVERY offering mapping (or, for a group, every offerable member) has a
	// (speech, yes) verdict and passes both flavor stages of a speech request
	// (the application's openai_audio and, for an agent-launched model with a
	// spec, the spec's): AND aggregation, fail-closed, exactly like Image. It is
	// speechFlagsByName's result, the one speech fold ModelOffering.Capable asks
	// too, so the portal chat offers a speech turn only for a model the redirect
	// would also name. It is INDEPENDENT of Image and Vision: Speech means the
	// model SYNTHESISES audio from text, and another capability's yes verdict
	// never makes a model a speech candidate.
	Speech bool `json:"speech"`
	// Decision is true only when POST /v1/systemone would serve the model --
	// EVERY offering mapping (or, for a group, every offerable member) has a
	// System One route (routing.EffectiveSystemOneRoute over its decision and
	// decision_openai verdicts, ADR-100), declares the decisions flavor (the
	// application's and, for an agent-launched model with a spec, the spec's)
	// and has its effective systemone mode not disabled
	// (routing.MappingServesDecisionEndpoint): AND aggregation, fail-closed,
	// exactly like Speech. An emulate route (#380) needs no verdict and counts
	// only for a token with the decisions_emulation opt-in. It is
	// decisionFlagsByName's result, the one decision fold ModelOffering.Capable
	// asks too, and GET /v1/systemone/models lists only the rows that carry it.
	// Always present, like its sibling flags.
	Decision bool `json:"decision"`
	// DecisionOpenAI is true only when the upstream serves POST /v1/decisions
	// natively (the decision_openai verdict, ADR-098, counted only on a kind that
	// can take that passthrough): the same AND aggregation over the offering
	// mappings, via decisionOpenAIFlagsByName. It is the native-verdict flag
	// alone: Decision folds the System One route, which a decision_openai-only
	// mapping can also have by translation, so the two flags are independent.
	// Always present.
	DecisionOpenAI bool `json:"decision_openai"`
	// Transcription is true only when the transcription endpoint would serve the
	// model -- EVERY offering mapping (or, for a group, every offerable member) has
	// a (transcription, yes) verdict and passes both flavor stages of a
	// transcription request (the application's openai_audio and, for an
	// agent-launched model with a spec, the spec's): AND aggregation, fail-closed,
	// exactly like Speech. It is transcriptionFlagsByName's result, the one
	// transcription fold ModelOffering.Capable asks too, so the portal chat offers
	// a transcription turn only for a model the redirect would also name. It is
	// INDEPENDENT of Speech, Image and Vision: Transcription means the model
	// TRANSCRIBES audio to text, and another capability's yes verdict never makes
	// a model a transcription candidate -- a pure-ASR model folds
	// transcription=true, speech=false.
	Transcription bool `json:"transcription"`
	// SpeechClone marks a speech model that synthesises in a REFERENCE voice
	// (audio.cpp task "clon"): it REFINES Speech without changing it. Speech
	// stays true -- the direct /v1/audio/speech endpoint still serves a clone
	// model to a bearer client that can supply the reference voice -- while
	// SpeechClone lets the portal chat picker EXCLUDE it, because a text-only
	// speech composer has no way to supply that voice and every send would fail
	// upstream (#252, the audio counterpart of the picker-offers-what-send-fails
	// problem), unless the model has configured presets (SpeechCloneVoices,
	// #301). Unlike Speech it is the INVERSE of a fail-closed fold: it answers
	// "should the picker HIDE this?", so it is an OR across a model's mappings
	// (any clone mapping sets it, since a send could route there) and a group's
	// offerable members, and it is fail-OPEN -- a speech model whose task is
	// unknown, or whose agent predates the verdict, is SpeechClone:false and stays
	// offered. It is speechCloneFlagsByName's result and gates NO route; no request
	// ever requires it. Independent of Transcription (one audio.cpp task decides
	// both speech and transcription, so a clone model is transcription:false).
	SpeechClone bool `json:"speech_clone"`
	// SpeechCloneVoices marks a clone speech model that is CONFIGURED for the chat
	// picker: every one of the name's clone mappings has preset voices cached, so
	// a text-only composer can drive it without supplying a reference voice. The
	// picker offers a speech model when `speech && (!speech_clone ||
	// speech_clone_voices)`, which re-opens the clone models SpeechClone hides
	// that have presets, and only those. Where SpeechClone is the fail-open OR
	// ("hide if ANY mapping is a clone"), this is the fail-closed AND ("offer
	// only if EVERY clone mapping has presets"): a name mixing a preset clone and
	// a reference-only clone stays hidden, because a send could route to the
	// reference-only mapping and fail.
	// A name with no clone mapping is true vacuously, which is harmless because
	// the picker reads it only when speech_clone is set. It is
	// speechCloneVoicesByName's result and gates NO route; no request ever
	// requires it.
	SpeechCloneVoices bool `json:"speech_clone_voices"`
	// Embedding is true only when EVERY offering mapping (or, for a group, every
	// offerable member) has an "embedding" capability row whose verdict is yes
	// (AND aggregation, fail-closed), exactly like Image. It is INDEPENDENT of
	// every other flag: Embedding means the model produces vector embeddings, and
	// another capability's yes verdict never sets it. It is verdictYesFlagsByName's
	// result and, unlike Speech and Transcription, has no flavor half -- the
	// gateway serves no embeddings endpoint, so there is nothing for an
	// application's flavors to gate. It gates NO route; no request ever requires
	// it, and what it feeds is the UI (the operator's capability controls and the
	// model-role grouping) and the role derivation behind Role.
	Embedding bool `json:"embedding"`
	// Rerank is Embedding's twin for the "rerank" capability: true only when EVERY
	// offering mapping (or, for a group, every offerable member) has a (rerank,
	// yes) verdict. Same fold, same independence, same absence of any route.
	Rerank bool `json:"rerank"`
	// SpeechVoiceDesign marks a speech model that accepts a natural-language
	// voice description in the speech request's instructions field (voice
	// design, routing.CapabilitySpeechVoiceDesign). It is the fail-closed AND
	// of Embedding: true only when EVERY offering mapping (or, for a group,
	// every offerable member) has a (speech_voice_design, yes) row, which only
	// an operator ever writes. It gates NO route; what reads it is the portal
	// chat speech composer, which shows its voice-description field only when
	// it is true. (The chat speech run re-folds the verdict itself, over the
	// run's offerable speech mappings, before it forwards a description.)
	SpeechVoiceDesign bool `json:"speech_voice_design"`
	// Reasoning is the model's aggregated reasoning levels (see
	// reasoningByName); nil, and omitted, when there are none.
	Reasoning *ModelReasoningDTO `json:"reasoning,omitempty"`
	// Role is the model's single derived role -- one of the routing.ModelRole
	// values ("asr", "tts", "image", "embedding", "reranker", "chat", "other"),
	// never empty: routing.DeriveRole over each offering mapping's runtime type
	// and yes verdicts (roleByName), so it is the same derivation the agent's
	// pushed AgentRuntimeSpecDTO.Role carries and the editor's grouping and the
	// agent's eviction cannot diverge. Unlike the capability flags above it is
	// NOT an AND: a name offered by several mappings takes the best-ranked of their
	// roles (routing.RoleRank), and a group the best-ranked of its offerable
	// members', because a role is established by evidence and a mapping that knows
	// nothing is not evidence against one that does. An alias carries its target's
	// role; a name no mapping offers (a vendor-only model) and the unconfigured
	// seed list are "other". It gates nothing.
	Role string `json:"role"`
	// OriginalModelID is set ONLY on a generated Claude alias row (the token's
	// claude_model_aliases setting): the real gateway model/group id the
	// `anthropic-local-<hash>` ID resolves to. DisplayName on such a row is the
	// target's honest label. Every other row, manual override aliases included,
	// leaves it empty: a manual alias may intentionally hide its target.
	OriginalModelID string `json:"original_model_id,omitempty"`
}

type ServerOwnerDTO struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
}

// NetbirdGroupRefDTO is a NetBird policy-group reference (id + display name)
// surfaced on ServerDTO. Ids/names are non-secret references.
type NetbirdGroupRefDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ServerDTO struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Domain string `json:"domain"`
	// ServerPathSuffix is an optional URL path segment appended to the origin
	// (scheme://domain:port) when composing the reachable base URL. Empty = none.
	ServerPathSuffix string `json:"server_path_suffix"`
	// Roles are the roles the server carries (ai, storage), canonical order.
	Roles        []string         `json:"roles"`
	Status       string           `json:"status"`
	HealthStatus string           `json:"health_status"`
	Owners       []ServerOwnerDTO `json:"owners"`
	LastSeenAt   *time.Time       `json:"last_seen_at"`
	CreatedAt    time.Time        `json:"created_at"`
	// NetBird integration. NetbirdEnabled marks the server as a NetBird peer;
	// NetbirdSetupKeyID / NetbirdGroupID / NetbirdPeerID / NetbirdConnected surface
	// the enrolled + synced state (a non-secret reference — the tracking-group id is
	// the NetBird group the enrolling peer is added to, safe to display).
	NetbirdEnabled    bool   `json:"netbird_enabled"`
	NetbirdSetupKeyID string `json:"netbird_setup_key_id"`
	NetbirdGroupID    string `json:"netbird_group_id"`
	NetbirdPeerID     string `json:"netbird_peer_id"`
	NetbirdConnected  bool   `json:"netbird_connected"`
	// NetbirdGroupIDs is the peer's NetBird POLICY group membership (excluding the
	// tracking group), tolerantly decoded from the opaque netbird_group_ids column
	// (the sync mirror). Always a non-nil slice ([] when none / malformed).
	NetbirdGroupIDs []NetbirdGroupRefDTO `json:"netbird_group_ids"`
	// NetbirdPeerManaged marks a server whose NetBird peer + setup key originated
	// from a gateway-generated setup key (create hook / enroll / regenerate) —
	// "portal-created". A peer bound MANUALLY via the linkage editor is NOT managed.
	// The delete-server checkbox pre-checks the peer/key cleanup for managed servers.
	NetbirdPeerManaged bool `json:"netbird_peer_managed"`
	// NetbirdPolicyOverride is the per-server policy opt-in/opt-out override:
	// "" (follow the effective scope) / "include" / "exclude". Non-secret; the
	// frontend policy panel reads + writes it.
	NetbirdPolicyOverride string `json:"netbird_policy_override"`
	// NetbirdAllowPing lets the gateway ICMP-ping this server (adds its tracking group
	// to the op-gw-ping-servers destination set when the account-wide allow-all switch
	// is off). Non-secret; the frontend reads + writes it.
	NetbirdAllowPing bool `json:"netbird_allow_ping"`
	// NetbirdPingExclude is the per-server ping opt-out (see routing.AIServer).
	NetbirdPingExclude bool `json:"netbird_ping_exclude"`
	// CertificateOverride is the per-server certificate-management opt-in/opt-out:
	// "" (follow cert_server_scope) / "include" / "exclude". Non-secret; the
	// certificates view reads + writes it via SetServerCertificateOverride.
	CertificateOverride string `json:"certificate_override"`
	// HTTPSSwitchOverride is the per-server https-auto-switch opt-in/opt-out
	// (P4): "" (follow cert_https_switch_mode) / "include" / "exclude". Mirrors
	// CertificateOverride; non-secret. Written via SetServerHTTPSSwitchOverride;
	// its MEANING is mode-dependent, resolved by httpsSwitchInScope.
	HTTPSSwitchOverride string `json:"https_switch_override"`
	// NetbirdSetupKey is the freshly-generated setup-key VALUE, returned ONLY by
	// CreateServer (display-once) — it is never persisted and never present on a
	// List/Get DTO (omitempty). NetbirdError carries a best-effort create-hook
	// failure so the server is still created but the operator is told the key
	// could not be generated (mirrors the SMTP invite email_sent/email_error).
	NetbirdSetupKey string `json:"netbird_setup_key,omitempty"`
	// NetbirdSetupCommand is the ready-to-paste `netbird up` console command
	// (contains the display-once setup key). Returned ONLY alongside NetbirdSetupKey
	// by CreateServer/RegenerateNetbirdKey — display-once, never persisted, never on
	// a List/Get DTO (omitempty).
	NetbirdSetupCommand string `json:"netbird_setup_command,omitempty"`
	NetbirdError        string `json:"netbird_error,omitempty"`
	// AgentStatus is the live derived ServerAgent presence: "active" (reporting
	// within the effective window), "inactive" (an agent token is configured but
	// not currently reporting), or "unconfigured" (no agent token at all).
	AgentStatus string `json:"agent_status"`
	// ClockOffsetMS is the agent's clock offset in milliseconds: the time
	// stamp the agent put on its latest telemetry sample minus the gateway's
	// receive time of it, signed (positive = the agent's clock runs ahead).
	// Energy attribution reads each host's samples by the agent's own time
	// stamps, so a large offset shifts the window a host's energy part
	// integrates. Derived, never stored; null until the agent reports after
	// the gateway started.
	ClockOffsetMS *int64 `json:"clock_offset_ms"`
	// TLSProxyState says what the gateway's TLS proxy is doing on this server,
	// so the per-application proxy opt-out can be rendered with a true reason
	// instead of appearing out of nowhere: "out_of_scope" | "unknown" |
	// "agent_off" | "proxy". Derived, never stored — see tlsProxyState for the
	// durable-floor/volatile-upgrade rule and why only "out_of_scope" may hide
	// the control.
	TLSProxyState string `json:"tls_proxy_state"`
	// AgentPresenceTimeoutSeconds is the per-server override (seconds) for "the
	// agent is delivering values"; 0 = follow the system-wide default.
	AgentPresenceTimeoutSeconds int `json:"agent_presence_timeout_seconds"`
	// GPULegacyVendor is the vendor an empty GPU vendor stands for on this
	// server (set by the backfill from the first vendor-reporting hardware
	// report); empty until one arrived. GPUVendorNote is the review note a
	// backfill on a mixed-vendor host raised, until an operator dismisses it
	// (DismissServerGPUVendorNote).
	GPULegacyVendor string `json:"gpu_legacy_vendor,omitempty"`
	GPUVendorNote   bool   `json:"gpu_vendor_note,omitempty"`
	// RuntimeMaxProcesses / ManagedRuntimeOnly (Task 6, migration 66) mirror
	// routing.AIServer's fields of the same name: how many agent-managed
	// runtime processes (server_agent applications) may run concurrently on
	// this server (0 = unlimited), and whether the server is restricted to
	// agent-managed runtime applications only (gating CreateApplication --
	// see ErrServerManagedRuntimeOnly).
	RuntimeMaxProcesses int  `json:"runtime_max_processes"`
	ManagedRuntimeOnly  bool `json:"managed_runtime_only"`
	// Energy-attribution config (purely additive — no engine consumes these
	// yet). All default 0 = "unset / use default".
	EstimatedWatts float64 `json:"estimated_watts"`
	IdleWatts      float64 `json:"idle_watts"`
	PricePerKwh    float64 `json:"price_per_kwh"`
	Pue            float64 `json:"pue"`
	// PriceUnit is the display unit for PricePerKwh (migration v37, additive
	// display metadata — the canonical price stays EUR/kWh; the frontend
	// converts for display/entry). Always a normalized value (see
	// NormalizePriceUnit).
	PriceUnit string `json:"price_unit"`
	// AdminGroups is the server's linked admin-group set (id+name; migration
	// v50, server_admin_groups), the containment/authorization basis
	// authorizeServer/ListServers consume (Phase B, spec 2026-08-10). Always a
	// non-nil slice ([] when ungrouped); a group that vanished between the
	// link write and this read is skipped (best-effort name resolution).
	AdminGroups []GroupRefDTO `json:"admin_groups"`
	// SystemGroupID/SystemGroupName are the server's containment root -- the
	// system-tier group every linked admin group must be a child of ("" for
	// an ungrouped legacy server). SystemGroupName is a best-effort lookup
	// (empty when SystemGroupID is "" or the group has since vanished). No
	// secret in either field.
	SystemGroupID   string `json:"system_group_id"`
	SystemGroupName string `json:"system_group_name"`
	// NetbirdIP is the peer's mesh address as last synced; read-only (never
	// accepted in a request), "" when unknown or NetBird is off.
	NetbirdIP string `json:"netbird_ip"`
	// LANAddress is the optional IPv4 LAN address the server uses for RPC
	// cluster traffic; LANBindOnly makes an RPC member listen on it only.
	LANAddress  string `json:"lan_address"`
	LANBindOnly bool   `json:"lan_bind_only"`
	// LANSource is the stored LAN address source (auto, interface or
	// manual; "" never leaves the service, a pre-migration row reads as
	// manual with a lan_address, else auto). LANInterfaceID is the chosen
	// reported interface under "interface". LAN is the effective resolution
	// derived from them and the last agent-reported interface list.
	LANSource      string           `json:"lan_source"`
	LANInterfaceID string           `json:"lan_interface_id"`
	LAN            LANResolutionDTO `json:"lan"`
	// LANAddressChanges are the recent changes of the server's lan cluster
	// addresses the gateway's cluster orchestration saw, across every
	// cluster the server takes part in, newest first: as a member its dial
	// address, as a head its identity. A head the reader may not see is
	// anonymous: no HeadSpecID and no HeadName. In memory only: a gateway restart starts it empty. Always a
	// non-nil list.
	LANAddressChanges []ServerLANAddressChangeDTO `json:"lan_address_changes"`
	// RPCMemberEnabled offers the server as an automatic llama.cpp RPC
	// member; RPCAllowedHeadGroups are the admin-group ids whose heads may
	// use it. Always a non-nil list.
	RPCMemberEnabled     bool     `json:"rpc_member_enabled"`
	RPCAllowedHeadGroups []string `json:"rpc_allowed_head_groups"`
}

type ServerListResponse struct {
	Data []ServerDTO `json:"data"`
}

type CreateServerRequest struct {
	// Roles is what the server is for (ai, storage); empty means [ai]. A
	// non-system caller needs the manage right of every requested role.
	Roles            []string `json:"roles"`
	Name             string   `json:"name"`
	Domain           string   `json:"domain"`
	ServerPathSuffix string   `json:"server_path_suffix"`
	Status           string   `json:"status"`
	OwnerIDs         []string `json:"owner_ids"`
	// NetbirdEnabled flags the server as a NetBird network peer (honored only when
	// the NetBird module is enabled; otherwise forced false). On create it triggers
	// the best-effort setup-key generation hook.
	NetbirdEnabled bool `json:"netbird_enabled"`
	// NetbirdPolicyOverride sets the per-server NetBird policy opt-in/opt-out
	// ('' | 'include' | 'exclude'). Enforced for a non-system-admin (see CreateServer).
	NetbirdPolicyOverride string `json:"netbird_policy_override"`
	// AgentPresenceTimeoutSeconds is the per-server agent-presence-window
	// override (seconds); nil = follow the system default (stored as 0). Must be
	// >= 0 when set.
	AgentPresenceTimeoutSeconds *int `json:"agent_presence_timeout_seconds,omitempty"`
	// RuntimeMaxProcesses / ManagedRuntimeOnly (Task 6): nil = default (0 /
	// false). RuntimeMaxProcesses must be >= 0 when set (else
	// ErrServerRuntimeLimitInvalid).
	RuntimeMaxProcesses *int  `json:"runtime_max_processes,omitempty"`
	ManagedRuntimeOnly  *bool `json:"managed_runtime_only,omitempty"`
	// Energy-attribution config (purely additive — no engine consumes these
	// yet). nil = unset (stored as 0). Must be >= 0 when set.
	EstimatedWatts *float64 `json:"estimated_watts,omitempty"`
	IdleWatts      *float64 `json:"idle_watts,omitempty"`
	PricePerKwh    *float64 `json:"price_per_kwh,omitempty"`
	Pue            *float64 `json:"pue,omitempty"`
	// PriceUnit is the display unit for PricePerKwh; nil/"" = default
	// ("eur_cent" via NormalizePriceUnit).
	PriceUnit *string `json:"price_unit,omitempty"`
	// AdminGroupIDs is the set of ADMIN-tier groups the new server is linked
	// to (server_admin_groups, migration v50) -- mandatory for EVERY caller,
	// including system-scope (Phase B, spec 2026-08-10). Every chosen group
	// must share one parent (system-tier) group, which becomes the server's
	// SystemGroupID containment root; see validateAdminGroupIDs.
	AdminGroupIDs []string `json:"admin_group_ids"`
	// SystemGroupID is an optional system-admin convenience cross-check: when
	// set (system-scope only), every chosen AdminGroupIDs entry's parent must
	// equal it, or the create is rejected as a parent mismatch.
	SystemGroupID string `json:"system_group_id"`
	// RPC cluster settings (nil = default: empty / false / no head groups).
	// LANAddress must be empty or an IPv4 literal; every RPCAllowedHeadGroups
	// entry must be an existing admin group.
	LANAddress           *string   `json:"lan_address,omitempty"`
	LANBindOnly          *bool     `json:"lan_bind_only,omitempty"`
	RPCMemberEnabled     *bool     `json:"rpc_member_enabled,omitempty"`
	RPCAllowedHeadGroups *[]string `json:"rpc_allowed_head_groups,omitempty"`
}

type UpdateServerRequest struct {
	Name             *string   `json:"name,omitempty"`
	Domain           *string   `json:"domain,omitempty"`
	ServerPathSuffix *string   `json:"server_path_suffix,omitempty"`
	Status           *string   `json:"status,omitempty"`
	OwnerIDs         *[]string `json:"owner_ids,omitempty"`
	// NetbirdEnabled toggles the NetBird flag (honored only when the module is
	// enabled). UpdateServer sets the flag but does NOT generate a setup key.
	NetbirdEnabled *bool `json:"netbird_enabled,omitempty"`
	// AgentPresenceTimeoutSeconds is the per-server agent-presence-window
	// override (seconds); a supplied 0 resets to "follow the system default".
	// Must be >= 0 when set.
	AgentPresenceTimeoutSeconds *int `json:"agent_presence_timeout_seconds,omitempty"`
	// RuntimeMaxProcesses / ManagedRuntimeOnly (Task 6): a supplied 0/false
	// resets to the default. RuntimeMaxProcesses must be >= 0 when set (else
	// ErrServerRuntimeLimitInvalid).
	RuntimeMaxProcesses *int  `json:"runtime_max_processes,omitempty"`
	ManagedRuntimeOnly  *bool `json:"managed_runtime_only,omitempty"`
	// Energy-attribution config (purely additive — no engine consumes these
	// yet); a supplied 0 resets to "unset". Must be >= 0 when set.
	EstimatedWatts *float64 `json:"estimated_watts,omitempty"`
	IdleWatts      *float64 `json:"idle_watts,omitempty"`
	PricePerKwh    *float64 `json:"price_per_kwh,omitempty"`
	Pue            *float64 `json:"pue,omitempty"`
	// PriceUnit is the display unit for PricePerKwh; a supplied "" normalizes
	// to the default ("eur_cent" via NormalizePriceUnit).
	PriceUnit *string `json:"price_unit,omitempty"`
	// RPC cluster settings; same validation as on create. A supplied empty
	// LANAddress or head-group list clears the value.
	LANAddress *string `json:"lan_address,omitempty"`
	// LANSource (auto, interface or manual) and LANInterfaceID choose where
	// the LAN address comes from. A lan_address without lan_source selects
	// manual; clearing it under manual selects auto.
	LANSource            *string   `json:"lan_source,omitempty"`
	LANInterfaceID       *string   `json:"lan_interface_id,omitempty"`
	LANBindOnly          *bool     `json:"lan_bind_only,omitempty"`
	RPCMemberEnabled     *bool     `json:"rpc_member_enabled,omitempty"`
	RPCAllowedHeadGroups *[]string `json:"rpc_allowed_head_groups,omitempty"`
}

func (s *Service) CurrentUser(ctx context.Context, token auth.Token) (CurrentUser, error) {
	user, err := s.users.UserByID(ctx, token.UserID)
	if err != nil {
		return CurrentUser{}, err
	}
	// No session is in scope here, so the three System-Admin-mode fields are
	// always zero-valued (elevated=false, expiresAt=zero, requirePassword=
	// false) — see NewCurrentUser. Callers that DO have a session overlay the
	// real elevation state afterward (e.g. gateway's handlePortalMe) or build
	// the DTO via gateway's currentUserDTO instead, which passes the real
	// values straight through to NewCurrentUser.
	return NewCurrentUser(user, s.activeTOTPMode(ctx), false, time.Time{}, false), nil
}

// DisplayNames resolves user display names for the given ids, best-effort:
// unknown/errored ids are simply absent from the map. Used by the gateway's
// running-connections endpoint to label rows with the user (like the usage
// table's denormalised user_name).
func (s *Service) DisplayNames(ctx context.Context, ids []string) map[string]string {
	out := make(map[string]string)
	seen := make(map[string]bool)
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if u, err := s.users.UserByID(ctx, id); err == nil && u.DisplayName != "" {
			out[id] = u.DisplayName
		}
	}
	return out
}

// UserPreferences returns the user's stored UI preferences as a key -> raw JSON
// map (an empty, non-nil map when none are stored). Each stored value is returned
// opaquely as json.RawMessage.
func (s *Service) UserPreferences(ctx context.Context, userID string) (map[string]json.RawMessage, error) {
	prefs, err := s.uiPrefs.UIPreferences(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(prefs))
	for _, pref := range prefs {
		out[pref.Key] = json.RawMessage(pref.ValueJSON)
	}
	return out, nil
}

// SetUserPreference upserts a single opaque JSON value under key for the user.
// An empty key is rejected.
func (s *Service) SetUserPreference(ctx context.Context, userID, key string, value json.RawMessage) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return ErrPreferenceKeyRequired
	}
	return s.uiPrefs.SetUIPreference(ctx, userID, key, string(value))
}

func (s *Service) ListTokens(ctx context.Context, token auth.Token) (TokenListResponse, error) {
	return s.tokensForUser(ctx, token.UserID)
}

// UserTokens is the admin-scoped variant of ListTokens: it lists any user's
// tokens (incl. the synthetic ChatSession row) — admin-sensitive since it
// exposes another user's tokens, even though it is itself a read. The HTTP
// layer already sits behind requireWebScope("admin"); as of PT-2 Part 2 this
// also checks isAdmin(principal) itself (ErrPrincipalForbidden otherwise) as
// defense-in-depth against a future internal caller that bypasses the HTTP
// gate.
func (s *Service) UserTokens(ctx context.Context, principal auth.Token, userID string) (TokenListResponse, error) {
	if !isAdmin(principal) {
		return TokenListResponse{}, ErrPrincipalForbidden
	}
	return s.tokensForUser(ctx, userID)
}

// tokensForUser lists userID's real tokens with the synthetic, non-deletable
// ChatSession row prepended, carrying that user's profile chat flags. A user
// lookup failure falls back to false/false (and omits the chat row's
// vendor_access, so the editor stays disabled) rather than failing the whole list;
// the frontend localizes the display name via is_chat_session.
func (s *Service) tokensForUser(ctx context.Context, userID string) (TokenListResponse, error) {
	records, err := s.tokens.TokensByUser(ctx, userID)
	if err != nil {
		return TokenListResponse{}, err
	}
	var chatLog, chatSecret bool
	var chatVendorAccess *VendorAccessDTO
	if s.users != nil {
		if user, err := s.users.UserByID(ctx, userID); err == nil {
			chatLog = user.ChatLogCommunication
			chatSecret = user.ChatSecret
			chatVendorAccess = chatSessionVendorAccessDTO(user.ChatVendorAccess)
		}
	}
	chat := TokenDTO{
		ID:               ChatSessionTokenID,
		Name:             ChatSessionTokenID,
		Status:           store.TokenStatusActive,
		Scopes:           []string{},
		LogCommunication: chatLog,
		Secret:           chatSecret,
		VendorAccess:     chatVendorAccess,
		IsChatSession:    true,
		Deletable:        false,
	}
	out := make([]TokenDTO, 0, len(records)+1)
	out = append(out, chat)
	for _, record := range records {
		out = append(out, s.tokenDTO(ctx, record))
	}
	return TokenListResponse{Data: out}, nil
}

func (s *Service) CreateToken(ctx context.Context, owner auth.Token, req CreateTokenRequest) (CreateTokenResponse, error) {
	// claude_effort_compatibility is a management setting (see
	// principalMayManageTokenSetting): creating a token WITH the opt-in is
	// refused to an inference-only bearer. Checked first, before any lookup or
	// the record is assembled, so a refused request has no side effect at all.
	if req.ClaudeEffortCompatibility && !principalMayManageTokenSetting(owner) {
		return CreateTokenResponse{}, ErrPrincipalForbidden
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return CreateTokenResponse{}, ErrTokenNameRequired
	}
	scopes, err := validateTokenScopes(owner, req.Scopes)
	if err != nil {
		return CreateTokenResponse{}, err
	}
	taken, err := s.tokenNameTaken(ctx, owner.UserID, name, "")
	if err != nil {
		return CreateTokenResponse{}, err
	}
	if taken {
		return CreateTokenResponse{}, ErrTokenNameConflict
	}
	// One offering lookup feeds all three model-valued settings below.
	callable := s.callableModelNames(ctx, owner)
	override, err := validateModelOverride(callable, req.ModelOverride)
	if err != nil {
		return CreateTokenResponse{}, err
	}
	overrideRules, err := validateModelOverrideRules(callable, req.ModelOverrideMap)
	if err != nil {
		return CreateTokenResponse{}, err
	}
	redirect, redirectBlocked, fallback, err := validateUnknownModelRedirect(
		func() map[string]struct{} { return callable }, req.UnknownModelRedirect, req.UnknownModelRedirectBlocked, req.UnknownModelFallback)
	if err != nil {
		return CreateTokenResponse{}, err
	}
	if err := s.validateVendorAccess(ctx, userTokenPrincipal(owner), req.VendorAccess); err != nil {
		return CreateTokenResponse{}, err
	}
	projectID, err := s.assignTokenProject(ctx, owner.UserID, req.ProjectID)
	if err != nil {
		return CreateTokenResponse{}, err
	}
	serverOverride := s.validateServerOverride(ctx, owner, req.ServerOverride)
	serverOverrideForce := req.ServerOverrideForceUnreachable && serverOverride != ""
	now := s.clock().UTC()
	secret, err := s.secretGenerator()
	if err != nil {
		return CreateTokenResponse{}, err
	}
	scopesJSON, err := json.Marshal(scopes)
	if err != nil {
		return CreateTokenResponse{}, err
	}
	record := store.TokenRecord{
		ID:                             s.idGenerator(),
		UserID:                         owner.UserID,
		Name:                           name,
		Status:                         store.TokenStatusActive,
		Scopes:                         string(scopesJSON),
		ExpiresAt:                      req.ExpiresAt,
		CreatedAt:                      now,
		UpdatedAt:                      now,
		ModelOverride:                  override,
		ModelOverrideMap:               store.EncodeModelOverrideRules(overrideRules),
		LogCommunication:               req.LogCommunication,
		Secret:                         req.Secret,
		ProjectID:                      projectID,
		ServerOverride:                 serverOverride,
		ServerOverrideForceUnreachable: serverOverrideForce,
		// LastUsedModel is deliberately absent: a fresh token has never routed
		// anything, and only the inference path ever writes the marker.
		UnknownModelRedirect:         redirect,
		UnknownModelRedirectBlocked:  redirectBlocked,
		UnknownModelFallback:         fallback,
		VendorProviderAccess:         encodeVendorAccessDTO(req.VendorAccess),
		ClaudeModelAliases:           req.ClaudeModelAliases,
		ClaudeEffortCompatibility:    req.ClaudeEffortCompatibility,
		DecisionsConfidenceNormalize: req.DecisionsConfidenceNormalize,
		DecisionsEmulation:           req.DecisionsEmulation,
		ClaudeCodeUsageDisplay:       req.ClaudeCodeUsageDisplay,
		SendUsageLimits:              req.SendUsageLimits,
		CodexModelSwitchPrompt:       req.CodexModelSwitchPrompt,
	}
	if req.ClaudeCodeUsageDisplay {
		secret = claudeCodeTokenSecret(secret)
	}
	if err := s.tokens.CreatePlainToken(ctx, record, secret); err != nil {
		return CreateTokenResponse{}, err
	}
	record.SecretPrefix = secretPrefix(secret)
	return CreateTokenResponse{Token: s.tokenDTO(ctx, record), Secret: secret}, nil
}

func (s *Service) UpdateToken(ctx context.Context, owner auth.Token, tokenID string, req UpdateTokenRequest) (TokenDTO, error) {
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" {
		return TokenDTO{}, ErrTokenNotFound
	}
	if tokenID == ChatSessionTokenID {
		return TokenDTO{}, ErrTokenNotDeletable
	}
	record, err := s.tokens.TokenByID(ctx, tokenID)
	if err != nil || record.UserID != owner.UserID {
		return TokenDTO{}, ErrTokenNotFound
	}
	// claude_effort_compatibility is a management setting (see
	// principalMayManageTokenSetting): ANY change to it — on or off, on this
	// token or a sibling, including a token editing itself — is refused to an
	// inference-only bearer. Ownership is checked first so a foreign token id
	// is still a plain not-found. The whole request is rejected here, before
	// the first field is applied: the record is mutated in memory below and
	// persisted once at the end, so nothing — this flag or any other field in
	// the same request — can be half-written on a refusal.
	if req.ClaudeEffortCompatibility != nil && !principalMayManageTokenSetting(owner) {
		return TokenDTO{}, ErrPrincipalForbidden
	}
	// The flag shapes the secret, so only a rotation may change it; the same
	// value is accepted (a client writing a token back unchanged). Checked
	// before any field is applied, like the refusal above.
	if req.ClaudeCodeUsageDisplay != nil && *req.ClaudeCodeUsageDisplay != record.ClaudeCodeUsageDisplay {
		return TokenDTO{}, ErrTokenClaudeCodeUsageDisplayRequiresRotation
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			return TokenDTO{}, ErrTokenNameRequired
		}
		taken, err := s.tokenNameTaken(ctx, owner.UserID, name, record.ID)
		if err != nil {
			return TokenDTO{}, err
		}
		if taken {
			return TokenDTO{}, ErrTokenNameConflict
		}
		record.Name = name
	}
	if req.Scopes != nil {
		scopes, err := validateTokenScopes(owner, *req.Scopes)
		if err != nil {
			return TokenDTO{}, err
		}
		scopesJSON, err := json.Marshal(scopes)
		if err != nil {
			return TokenDTO{}, err
		}
		record.Scopes = string(scopesJSON)
	}
	if req.Status != nil {
		status := strings.TrimSpace(*req.Status)
		if status != store.TokenStatusActive && status != store.TokenStatusDisabled {
			return TokenDTO{}, ErrTokenStatusInvalid
		}
		record.Status = status
	}
	// The callable-name set every model-valued setting below is checked against
	// is built at most ONCE per update, and only when the request actually
	// touches one of them — an update about something else costs no offering
	// lookup at all.
	var callableSet map[string]struct{}
	callable := func() map[string]struct{} {
		if callableSet == nil {
			callableSet = s.callableModelNames(ctx, owner)
		}
		return callableSet
	}
	if req.ModelOverride != nil {
		override, err := validateModelOverride(callable(), *req.ModelOverride)
		if err != nil {
			return TokenDTO{}, err
		}
		record.ModelOverride = override
	}
	if req.ModelOverrideMap != nil {
		overrideRules, err := validateModelOverrideRules(callable(), *req.ModelOverrideMap)
		if err != nil {
			return TokenDTO{}, err
		}
		record.ModelOverrideMap = store.EncodeModelOverrideRules(overrideRules)
	}
	if req.VendorAccess != nil {
		if err := s.validateVendorAccess(ctx, userTokenPrincipal(owner), req.VendorAccess); err != nil {
			return TokenDTO{}, err
		}
		record.VendorProviderAccess = encodeVendorAccessDTO(req.VendorAccess)
	}
	if req.LogCommunication != nil {
		record.LogCommunication = *req.LogCommunication
	}
	if req.Secret != nil {
		record.Secret = *req.Secret
	}
	if req.ClaudeModelAliases != nil {
		record.ClaudeModelAliases = *req.ClaudeModelAliases
	}
	if req.ClaudeEffortCompatibility != nil {
		record.ClaudeEffortCompatibility = *req.ClaudeEffortCompatibility
	}
	if req.DecisionsConfidenceNormalize != nil {
		record.DecisionsConfidenceNormalize = *req.DecisionsConfidenceNormalize
	}
	if req.DecisionsEmulation != nil {
		record.DecisionsEmulation = *req.DecisionsEmulation
	}
	if req.SendUsageLimits != nil {
		record.SendUsageLimits = *req.SendUsageLimits
	}
	if req.CodexModelSwitchPrompt != nil {
		record.CodexModelSwitchPrompt = *req.CodexModelSwitchPrompt
	}
	if req.ProjectID != nil {
		projectID, err := s.assignTokenProject(ctx, owner.UserID, *req.ProjectID)
		if err != nil {
			return TokenDTO{}, err
		}
		record.ProjectID = projectID
	}
	if req.ServerOverride != nil {
		record.ServerOverride = strings.TrimSpace(*req.ServerOverride)
	}
	if req.ServerOverrideForceUnreachable != nil {
		record.ServerOverrideForceUnreachable = *req.ServerOverrideForceUnreachable
	}
	// Self-heal the EFFECTIVE server override (whatever this update leaves it
	// at — a freshly requested value, or the value already stored and
	// untouched by this request) against the owner's CURRENT server-manage
	// rights on EVERY update, not only when the request itself touches
	// ServerOverride: the owner may have lost manage rights on a previously
	// valid override since it was set, and any update is an opportunity to
	// notice and clear it rather than leaving a silently-unenforceable
	// override sitting in the record. validateServerOverride is a cheap no-op
	// (no AuthorizeServerManage call) when the effective value is already "".
	record.ServerOverride = s.validateServerOverride(ctx, owner, record.ServerOverride)
	if record.ServerOverride == "" {
		record.ServerOverrideForceUnreachable = false
	}
	// The three unknown-model-redirect settings are validated as ONE unit
	// whenever the request touches ANY of them, against the values this update
	// leaves them at: each one can invalidate the other two (switching the
	// redirect off clears both sub-settings), so validating them individually
	// would let an inconsistent combination through. Untouched, they are left
	// exactly as stored — nil means unchanged here as everywhere else, and no
	// re-validation is needed for them either, because an unroutable fallback
	// is inert (the redirect re-checks every candidate per request) rather than
	// dangerous the way a stale server override is.
	//
	// record.LastUsedModel is never assigned anywhere in this method: it is
	// carried through from the record just read, so an update can neither set
	// nor clear the redirect's own target.
	if req.UnknownModelRedirect != nil || req.UnknownModelRedirectBlocked != nil || req.UnknownModelFallback != nil {
		on, blocked, fallback := record.UnknownModelRedirect, record.UnknownModelRedirectBlocked, record.UnknownModelFallback
		if req.UnknownModelRedirect != nil {
			on = *req.UnknownModelRedirect
		}
		if req.UnknownModelRedirectBlocked != nil {
			blocked = *req.UnknownModelRedirectBlocked
		}
		if req.UnknownModelFallback != nil {
			fallback = *req.UnknownModelFallback
		}
		on, blocked, fallback, err := validateUnknownModelRedirect(callable, on, blocked, fallback)
		if err != nil {
			return TokenDTO{}, err
		}
		record.UnknownModelRedirect = on
		record.UnknownModelRedirectBlocked = blocked
		record.UnknownModelFallback = fallback
	}
	record.UpdatedAt = s.clock().UTC()
	if err := s.tokens.UpdateTokenMetadata(ctx, record); err != nil {
		return TokenDTO{}, err
	}
	return s.tokenDTO(ctx, record), nil
}

func (s *Service) DeleteToken(ctx context.Context, owner auth.Token, tokenID string) error {
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" {
		return ErrTokenNotFound
	}
	if tokenID == ChatSessionTokenID {
		return ErrTokenNotDeletable
	}
	record, err := s.tokens.TokenByID(ctx, tokenID)
	if err != nil || record.UserID != owner.UserID {
		return ErrTokenNotFound
	}
	return s.tokens.DeleteToken(ctx, record.ID)
}

// RotateToken replaces an existing token's secret in place, keeping its id,
// name, scopes, and settings (and therefore its usage history). The old secret
// stops working immediately; the fresh secret is returned once, exactly like
// CreateToken, so the frontend reuses the reveal flow. The chat-session pseudo
// id has no stored secret and is rejected as not-found. Owner-scoped: a foreign
// or missing token is ErrTokenNotFound with no existence leak. The secret keeps
// the token's Claude Code shape; req.ClaudeCodeUsageDisplay switches it, and
// the flag is stored together with the new hash so the two never disagree.
func (s *Service) RotateToken(ctx context.Context, owner auth.Token, id string, req RotateTokenRequest) (CreateTokenResponse, error) {
	id = strings.TrimSpace(id)
	if id == "" || id == ChatSessionTokenID {
		return CreateTokenResponse{}, ErrTokenNotFound
	}
	record, err := s.tokens.TokenByID(ctx, id)
	if err != nil || record.UserID != owner.UserID {
		return CreateTokenResponse{}, ErrTokenNotFound
	}
	secret, err := s.secretGenerator()
	if err != nil {
		return CreateTokenResponse{}, err
	}
	now := s.clock().UTC()
	if req.ClaudeCodeUsageDisplay != nil {
		record.ClaudeCodeUsageDisplay = *req.ClaudeCodeUsageDisplay
	}
	if record.ClaudeCodeUsageDisplay {
		secret = claudeCodeTokenSecret(secret)
	}
	if err := s.tokens.RotateUserTokenSecret(ctx, record.ID, auth.HashSecret(secret), secretPrefix(secret), record.ClaudeCodeUsageDisplay, now); err != nil {
		return CreateTokenResponse{}, err
	}
	record.SecretPrefix = secretPrefix(secret)
	record.UpdatedAt = now
	return CreateTokenResponse{Token: s.tokenDTO(ctx, record), Secret: secret}, nil
}

func (s *Service) tokenNameTaken(ctx context.Context, userID, name, excludeID string) (bool, error) {
	records, err := s.tokens.TokensByUser(ctx, userID)
	if err != nil {
		return false, err
	}
	target := strings.ToLower(strings.TrimSpace(name))
	for _, record := range records {
		if record.ID == excludeID {
			continue
		}
		if strings.ToLower(strings.TrimSpace(record.Name)) == target {
			return true, nil
		}
	}
	return false, nil
}

// callableModelNames is the set of names the owner can route to DIRECTLY,
// unioned over every API flavor: every model-valued token setting (the
// catch-all override, each rule's target, the redirect's fallback) is checked
// against this one set, so the three can never drift apart.
//
// Callable, not the LISTING, and not Existing — the distinction is the whole
// point (see ModelOffering):
//
//   - The LISTING (ModelsForFlavor / Models(), what a token sees advertised)
//     CONTAINS the token's own offered override ALIASES, which are not routable
//     names at all: an override alias is rewritten before routing, so accepting
//     one as a fallback would store a setting the redirect can never act on. It
//     also LOSES the model_settings "hidden" names, which route perfectly well
//     under their own name. ModelOffering carries no listing set for exactly
//     that reason.
//   - Existing ignores per-token reach entirely — it answers "does this name
//     exist anywhere", not "can this owner use it".
//   - Callable is exactly "a direct request for this name can succeed": the
//     same per-token reachability as the listing, minus the "locked"
//     (group-only) names, which a direct request cannot route to, plus the
//     merely-hidden ones, which it can.
//
// Every known flavor counts, openai_images and openai_audio included: a name
// valid for only one of them is still a valid setting, and every consumer
// re-checks the flavor per request. The decisions flavor is asked as its two
// endpoints (ModelOfferingFor: decisions for /v1/systemone, openai_decisions
// for /v1/decisions), so a name either one serves counts. A name that no flavor serves
// (routing.MappingServesAPIFlavor) is in no Callable set and therefore not a
// valid setting, although Models() still lists it. Groups share the model
// namespace and are therefore included by the same lookup.
//
// The set is built ONCE per create/update and passed to each validator, rather
// than rebuilt per entry: it costs one mapping traversal, one group-overlay
// load and one runtime-spec read per server_agent application, per flavor.
func (s *Service) callableModelNames(ctx context.Context, owner auth.Token) map[string]struct{} {
	out := make(map[string]struct{})
	for _, flavor := range append(slices.Clone(knownAPIFlavors), routing.APIFlavorOpenAIDecisions) {
		for name := range s.ModelOfferingFor(ctx, owner, flavor, nil).Callable {
			out[name] = struct{}{}
		}
	}
	return out
}

// validateModelOverride trims the requested override and, when non-empty,
// requires it to be a name the owner can route to directly (callable). Empty =
// override off.
func validateModelOverride(callable map[string]struct{}, model string) (string, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", nil
	}
	if _, ok := callable[model]; !ok {
		return "", ErrTokenModelOverrideInvalid
	}
	return model, nil
}

// validateModelOverrideRules trims and validates a per-requested-model override
// map: each entry's requested-model KEY is free text (arbitrary client model
// name, only required to be non-empty), and each row's TARGET must be a name
// the owner can route to directly (like the catch-all). The two listing
// switches are carried through UNCHANGED — they are a display concern and
// constrain nothing, so no row is ever complete or incomplete because of them.
// Fully-empty rows are dropped; a row with only one side filled, or a target
// that is not callable, is rejected with ErrTokenModelOverrideInvalid. Returns
// nil for an empty/all-dropped map.
func validateModelOverrideRules(callable map[string]struct{}, raw map[string]store.ModelOverrideRule) (map[string]store.ModelOverrideRule, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]store.ModelOverrideRule, len(raw))
	for k, rule := range raw {
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(rule.To)
		if key == "" && val == "" {
			continue // fully-empty row: drop
		}
		if key == "" || val == "" {
			return nil, ErrTokenModelOverrideInvalid // half-filled row
		}
		if _, ok := callable[val]; !ok {
			return nil, ErrTokenModelOverrideInvalid // target must be routable
		}
		rule.To = val
		out[key] = rule
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// validateUnknownModelRedirect normalizes the three redirect settings as ONE
// unit, because each of them can invalidate the other two.
//
// The two sub-settings are cleared whenever the redirect itself is off: storing
// a fallback that cannot apply invites the reading "it is configured, so it
// works". Mirrors ServerOverrideForceUnreachable against ServerOverride.
//
// A non-empty fallback is trimmed and must be a model or group the owner can
// actually route to — the same rule and the same error as an override target,
// because it is the same kind of value: a name the gateway will route to on the
// client's behalf. It is checked against the CALLABLE set specifically; see
// callableModelNames for why neither of the other two sets would do.
//
// The check is a configuration-time guard, not an enforcement point: the
// redirect re-checks its candidates against the live offering on every request,
// so a fallback that goes stale later is inert rather than dangerous.
//
// `callable` is a FUNCTION, not a set, because the two early returns above the
// only use of it are the common cases: an update that switches the redirect
// off, or leaves the fallback empty, needs no callable set at all — and
// building one costs a mapping traversal, a group-overlay load and one
// runtime-spec read per server_agent application, PER API FLAVOR
// (callableModelNames). Taking the set eagerly meant paying for it to reach a
// `return` that never looked at it.
func validateUnknownModelRedirect(callable func() map[string]struct{}, on, blocked bool, fallback string) (bool, bool, string, error) {
	if !on {
		return false, false, "", nil
	}
	fallback = strings.TrimSpace(fallback)
	if fallback == "" {
		return true, blocked, "", nil
	}
	if _, ok := callable()[fallback]; !ok {
		return false, false, "", ErrTokenModelOverrideInvalid
	}
	return true, blocked, fallback, nil
}

func validateTokenScopes(owner auth.Token, requested []string) ([]string, error) {
	scopes := requested
	if len(scopes) == 0 {
		scopes = []string{"gateway:use"}
	}
	out := make([]string, 0, len(scopes))
	for _, raw := range scopes {
		scope := strings.TrimSpace(raw)
		switch scope {
		case "gateway:use":
			if !hasGatewayUse(owner) && !isAdmin(owner) {
				return nil, ErrTokenScopeForbidden
			}
		case "admin":
			if !isAdmin(owner) {
				return nil, ErrTokenScopeForbidden
			}
		default:
			return nil, ErrTokenScopeInvalid
		}
		out = append(out, scope)
	}
	return out, nil
}

// Usage returns the paged, filtered activity list for the principal. scope=all is
// admin-gated (HasScope("admin") — admin or system_admin); anyone else is pinned to
// their own rows. HasCapture/CaptureLocked are resolved store-agnostically here —
// not by the usage store's SQL — via one best-effort CaptureReader.HasCaptures
// lookup over the page's row IDs. Per viewer (SP-2e): the owner (or an admin on a
// non-secret row) gets has_capture; an admin on another's secret row gets
// capture_locked (existence only, no content). A nil Captures, an empty page, or a
// lookup error all leave both flags false rather than failing the whole list.
//
// A non-nil error means the underlying store query failed — the caller (the
// gateway handler) must map it to a 500 rather than render the accompanying
// zero-value Page as "no matching rows" (see usage.Store.Query).
func (s *Service) Usage(principal auth.Token, q usage.Query) (usage.Page, error) {
	var comparePrice pricing.Price
	if q.CompareModel != "" {
		var err error
		if comparePrice, err = s.compareModelPrice(context.Background(), q.CompareModel); err != nil {
			return usage.Page{}, err
		}
	}
	s.applyUsageScope(context.Background(), &q, principal)
	page, err := s.usage.Query(q)
	if err != nil {
		return page, fmt.Errorf("usage: %w", err)
	}
	if q.CompareModel != "" {
		s.attachCompareCost(context.Background(), q, comparePrice, page.Data)
	}
	s.attachUsageCost(context.Background(), principal, page.Data)
	s.attachVendorCost(context.Background(), principal, page.Data)
	s.attachUsageAccountNames(context.Background(), principal, page.Data)
	if len(page.Data) == 0 || s.captures == nil {
		return page, nil
	}
	ids := make([]string, len(page.Data))
	for i, row := range page.Data {
		ids[i] = row.ID
	}
	presence, err := s.captures.HasCaptures(context.Background(), ids)
	if err != nil {
		log.Printf("portal: has_captures lookup failed for %d rows: %v", len(ids), err)
		return page, nil
	}
	admin := isAdmin(principal)
	for i := range page.Data {
		p, ok := presence[page.Data[i].ID]
		if !ok {
			continue
		}
		isOwner := principal.UserID == p.OwnerUserID
		switch {
		case isOwner || (!p.Secret && admin):
			page.Data[i].HasCapture = true
		case p.Secret && admin:
			page.Data[i].CaptureLocked = true
		}
	}
	return page, nil
}

// UsageStats returns the aggregate tiles + speed histograms under the same scope
// rule. Totals.TotalEnergyWh is a plain SUM from the store; Totals.TotalCostEUR
// is derived here in the portal layer from EnergyByServer (per-server energy)
// weighted by each server's resolved price (P3 §8) — the usage store itself
// never resolves pricing (it has no routing/settings dependency). A
// EnergyByServer error degrades TotalCostEUR to 0 rather than failing the
// whole stats response (cost is a best-effort derived display value).
//
// A non-nil error means the underlying store aggregate failed — the caller
// must map it to a 500 rather than render the accompanying zero-value Stats
// as "genuinely no matching rows" (see usage.Store.Stats).
func (s *Service) UsageStats(principal auth.Token, q usage.Query) (usage.Stats, error) {
	s.applyUsageScope(context.Background(), &q, principal)
	stats, err := s.usage.Stats(q)
	if err != nil {
		return stats, fmt.Errorf("usage stats: %w", err)
	}
	ctx := context.Background()
	sysDefault := s.systemDefaultPricePerKwh(ctx)
	if byServer, err := s.usage.EnergyByServer(ctx, q); err == nil {
		var totalCost float64
		for host, wh := range byServer {
			totalCost += wh / 1000 * s.resolveUsagePrice(ctx, host, sysDefault)
		}
		stats.Totals.TotalCostEUR = totalCost
	}
	for _, b := range s.filteredServerMemberParts(ctx, q, "") {
		stats.Totals.TotalEnergyWh += b.EnergyWh
		stats.Totals.TotalCostEUR += b.EnergyWh / 1000 * s.resolveUsagePrice(ctx, b.Host, sysDefault)
	}
	// Vendor cost is best-effort like the energy cost: a failed read leaves the
	// vendor totals at zero rather than failing the tiles.
	if buckets, err := s.usage.VendorTokenSums(ctx, q, ""); err != nil {
		log.Printf("portal: vendor token sums failed: %v", err)
	} else {
		sums := s.priceVendorBuckets(ctx, q, "", buckets)[""]
		stats.Totals.TotalAPIEquivUSD = sums.APIEquivUSD
		stats.Totals.TotalVendorCostEUR = sums.CostEUR
		stats.Totals.TotalVendorCostUSD = sums.CostUSD
		stats.Totals.VendorUnpricedRequests = sums.Unpriced
		stats.Totals.TotalVendorCostEstimated = sums.Estimated
	}
	return stats, nil
}

// filteredServerMemberParts returns, for a usage query filtered by server
// (Server or ServerExact), the energy the selected servers drew as llama.cpp
// RPC cluster members for requests other servers served, within the caller's
// scope and every other filter: energy-only MemberParts buckets per
// (groupBy value, member server). They add Wh and cost to an aggregate, never
// a request, count or token -- those stay with the serving server, and the
// request list (Usage) is not touched. A query without a server filter, no
// matching server, or a failed read yields nothing (cost and energy are
// best-effort display values here).
func (s *Service) filteredServerMemberParts(ctx context.Context, q usage.Query, groupBy string) []usage.GroupBucket {
	hosts := s.serverFilterHosts(ctx, q)
	if len(hosts) == 0 {
		return nil
	}
	// The store leaves out the requests the server filter itself selects, by
	// their own server name snapshot as the base aggregate matched them:
	// they already count in full. hosts (resolved by current names) only
	// chooses whose parts are added.
	buckets, err := s.usage.MemberPartEnergy(ctx, q, hosts, groupBy)
	if err != nil {
		log.Printf("portal: member part energy lookup failed: %v", err)
		return nil
	}
	return buckets
}

// serverFilterHosts resolves q's server filter to server ids by the servers'
// current names, as the stores match a request's server: Server is a
// case-insensitive substring of the name or the id, ServerExact the exact
// name (case-insensitive). nil when q has no server filter.
func (s *Service) serverFilterHosts(ctx context.Context, q usage.Query) []string {
	exact := q.HasServerExact || q.ServerExact != ""
	if (q.Server == "" && !exact) || s.routes == nil {
		return nil
	}
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		log.Printf("portal: server list for a usage server filter failed: %v", err)
		return nil
	}
	servers = aiRoleServers(servers)
	needle := strings.ToLower(q.Server)
	var hosts []string
	for _, srv := range servers {
		if q.Server != "" && !strings.Contains(strings.ToLower(srv.Name), needle) && !strings.Contains(strings.ToLower(srv.ID), needle) {
			continue
		}
		if exact && !strings.EqualFold(srv.Name, q.ServerExact) {
			continue
		}
		hosts = append(hosts, srv.ID)
	}
	return hosts
}

// UsageTimeSeries returns the bucketed activity time-series under the same scope
// rule as UsageStats (scope=all is admin-gated via applyUsageScope). A non-nil
// error means the underlying store aggregate failed — the caller must map it
// to a 500 rather than render the accompanying zero-value/empty TimeSeries as
// "genuinely no matching rows" (see usage.Store.TimeSeries).
func (s *Service) UsageTimeSeries(principal auth.Token, q usage.Query, bucketSecs int) (usage.TimeSeries, error) {
	s.applyUsageScope(context.Background(), &q, principal)
	ts, err := s.usage.TimeSeries(q, bucketSecs)
	if err != nil {
		return ts, fmt.Errorf("usage timeseries: %w", err)
	}
	return ts, nil
}

// systemDefaultPricePerKwh reads energy_default_price_per_kwh from the
// settings store (0 = unset). A nil settings store or a read error degrades
// to 0 (fail-open — cost is a best-effort derived display value, never an
// error path).
func (s *Service) systemDefaultPricePerKwh(ctx context.Context) float64 {
	if s.settings == nil {
		return 0
	}
	values, err := s.settings.SystemSettings(ctx)
	if err != nil {
		return 0
	}
	return EnergyDefaultPricePerKwh(values)
}

// resolveUsagePrice returns the effective electricity price (currency per
// kWh) to cost host's (an AI-server id, usage.Event.Host) energy
// attribution: the server's own PricePerKwh when set (>0), else sysDefault
// (already resolved by the caller once per call, not once per host). A nil
// routes store, a lookup error (e.g. the server was since deleted), or a
// zero server price all fall through to sysDefault — never an error, never a
// negative/derived cost.
func (s *Service) resolveUsagePrice(ctx context.Context, host string, sysDefault float64) float64 {
	if s.routes != nil {
		if server, err := s.routes.AIServerByID(ctx, host); err == nil && server.PricePerKwh > 0 {
			return server.PricePerKwh
		}
	}
	return sysDefault
}

// attachUsageCost sets CostEUR on each row: (EnergyWh/1000) * price(Host),
// where price is resolved via resolveUsagePrice ONCE per DISTINCT host (not
// once per row) — O(distinct servers), not O(rows). A row with energy parts
// (a llama.cpp RPC cluster request) costs the sum of its parts, each at its
// own host's price, and carries the parts themselves (EnergyParts) as the
// principal may see them (usagePartNamer); the parts of the whole page are
// read in one call, and a failed read falls back to pricing every row at its
// Host without parts. CostEUR and EnergyParts are transient display fields:
// never persisted and never read back from a store.
func (s *Service) attachUsageCost(ctx context.Context, principal auth.Token, rows []usage.Row) {
	if len(rows) == 0 {
		return
	}
	prices := &usagePricer{s: s, ctx: ctx, sysDefault: s.systemDefaultPricePerKwh(ctx), byHost: map[string]float64{}}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	parts, err := s.usage.EnergyPartsByEvents(ctx, ids)
	if err != nil {
		log.Printf("portal: energy parts lookup failed for %d rows: %v", len(ids), err)
		parts = nil
	}
	names := &usagePartNamer{s: s, ctx: ctx, principal: principal, byServer: map[string]usagePartName{}}
	for i := range rows {
		rowParts := parts[rows[i].ID]
		if len(rowParts) == 0 {
			rows[i].CostEUR = rows[i].EnergyWh / 1000 * prices.of(rows[i].Host)
			continue
		}
		rows[i].CostEUR, rows[i].EnergyParts = rowEnergyParts(rows[i], rowParts, prices, names)
	}
}

// rowEnergyParts is row's cost -- the sum of its parts, each at its own
// host's price -- and the parts as the Activity list shows them, each with
// its cost: the head named as the row names it, a member named only when
// names lets the viewer see its server, else an anonymous numbered member.
// Only the server's identity is hidden: its price is not secret from a
// requester whose request it served, since the row's cost already contains
// it.
func rowEnergyParts(row usage.Row, parts []usage.EnergyPart, prices *usagePricer, names *usagePartNamer) (float64, []usage.RowEnergyPart) {
	var total float64
	out := make([]usage.RowEnergyPart, 0, len(parts))
	member := 0
	for _, p := range parts {
		cost := p.Wh / 1000 * prices.of(p.ServerID)
		total += cost
		dto := usage.RowEnergyPart{Role: p.Role, EnergyWh: p.Wh, MarginalWh: p.MarginalWh, EnergySource: p.Source}
		name, visible := row.ServerName, true
		if p.Role != usage.EventHostRoleHead {
			member++
			dto.Member = member
			name, visible = names.of(p.ServerID)
		}
		dto.Cost = &cost
		if visible {
			dto.ServerName = name
		}
		out = append(out, dto)
	}
	return total, out
}

// usagePricer resolves each host's electricity price once per usage list
// (resolveUsagePrice).
type usagePricer struct {
	s          *Service
	ctx        context.Context
	sysDefault float64
	byHost     map[string]float64
}

func (p *usagePricer) of(host string) float64 {
	price, cached := p.byHost[host]
	if !cached {
		price = p.s.resolveUsagePrice(p.ctx, host, p.sysDefault)
		p.byHost[host] = price
	}
	return price
}

// usagePartName is a member server's name as a viewer may see it.
type usagePartName struct {
	name    string
	visible bool
}

// usagePartNamer resolves, once per server per usage list, whether the
// principal may see a member server -- the rule the server list uses
// (authorizeServer: system scope, an owner, or a manager of one of its admin
// groups) -- and its name if so.
type usagePartNamer struct {
	s         *Service
	ctx       context.Context
	principal auth.Token
	byServer  map[string]usagePartName
}

func (n *usagePartNamer) of(serverID string) (string, bool) {
	got, cached := n.byServer[serverID]
	if !cached {
		if n.s.routes != nil {
			if server, err := n.s.authorizeServer(n.ctx, n.principal, serverID); err == nil {
				got = usagePartName{name: server.Name, visible: true}
			}
		}
		n.byServer[serverID] = got
	}
	return got.name, got.visible
}

// attachUsageAccountNames sets AccountName on each vendor row (non-empty
// AccountID) to the name of the vendor account that served it, so the Activity
// list can show "vendor · account" instead of a bare vendor host. Like
// attachUsageCost it resolves ONCE per DISTINCT account id (not once per row)
// and the name is a transient display field: never persisted, never selected
// by a store.
//
// Visibility follows authorizeVendorAccountRead's read rule, because an account is a
// personal credential unless it has been shared: the name is set only when the
// principal owns the account, manages it as a CM while it is shared or full, can
// route to it as a member (provisioned into a resource group that contains it while
// it is shared or full), or is a system admin. For anyone else (a plain admin or a
// project member looking at someone else's row) it stays empty — the row's AccountID
// is still on the wire, only the name is withheld.
//
// Everything else is fail-soft and leaves the name empty rather than failing
// the list: a nil routing store, an account that no longer exists (usage_events.
// account_id has no foreign key, so a hard-deleted account leaves dangling
// ids by design) and any lookup error. It is deliberately NOT gated on the
// vendor_accounts_enabled master flag, so historical rows keep their name
// after an operator switches the feature off.
func (s *Service) attachUsageAccountNames(ctx context.Context, principal auth.Token, rows []usage.Row) {
	if s.routes == nil {
		return
	}
	nameByID := make(map[string]string)
	for i := range rows {
		id := rows[i].AccountID
		if id == "" {
			continue
		}
		name, cached := nameByID[id]
		if !cached {
			name = s.visibleVendorAccountName(ctx, principal, id)
			nameByID[id] = name
		}
		rows[i].AccountName = name
	}
}

// visibleVendorAccountName returns the name of the vendor account id when the
// principal may see it (the owner, a CM of the account while it is shared or full by
// its effective level, a member that can route to it through a resource group, or
// system scope — authorizeVendorAccountRead's read rule), else "". The name is the
// same at every tier: the member's view of an account carries it too. A missing
// account and a stranger's account are both ErrVendorAccountNotFound and both yield
// ""; any other lookup error is logged and also yields "" (the Activity list must
// never fail over a display name).
func (s *Service) visibleVendorAccountName(ctx context.Context, principal auth.Token, id string) string {
	acc, _, err := s.authorizeVendorAccountRead(ctx, principal, id)
	if err != nil {
		if !errors.Is(err, ErrVendorAccountNotFound) {
			log.Printf("portal: usage account-name lookup failed for %q: %v", id, err)
		}
		return ""
	}
	return acc.Name
}

// applyUsageScope is the single server-side authority gate for cross-user
// visibility. Cross-user (all-scope) access requires HasScope("admin") — i.e.
// role admin OR system_admin (sessionPrincipal grants "admin" to both).
// Everyone else — a plain gateway:use principal — is pinned to their own
// UserID EXCEPT for one additive widening (design spec §8, the feature's only
// behavior change on existing surface): a PROJECT-SCOPED query (group-by
// "project", or an exact project_id_exact filter) may instead be scoped to the
// caller's MEMBER projects (owner ∪ direct member ∪ member via an assigned
// group — see memberProjectIDs / Task 3), never wider. This method is on
// *Service (not a free function) because the project-scope path needs
// s.memberProjectIDs, which requires the ProjectStore/GroupStore deps.
//
// ScopeAll (not just an empty UserID) is what actually drops the user_id pin
// in every store (usage.Recorder.matchUsage / SQLiteStore's usageWhere/
// TimeSeries all gate the user_id predicate on `!q.ScopeAll`) — so the
// project-scope widening below sets q.ScopeAll = true alongside q.UserID = ""
// wherever it opens visibility; every other path returns with ScopeAll=false
// and UserID pinned, matching the pre-existing non-admin behavior exactly.
func (s *Service) applyUsageScope(ctx context.Context, q *usage.Query, principal auth.Token) {
	if isAdmin(principal) {
		if q.ScopeAll {
			q.ScopeAll = true
			q.UserID = ""
		} else {
			q.ScopeAll = false
			q.UserID = principal.UserID
		}
		// Admin-only "Bestimmter Nutzer" pin: overrides the all-scope so the list
		// shows just that user. HasTokenFilter/TokenID are left untouched here and
		// applied by the stores regardless of scope.
		if q.FilterUserID != "" {
			q.UserID = q.FilterUserID
			q.ScopeAll = false
		}
		return
	}

	// Non-admin. A FilterUserID smuggled by a plain user is ignored everywhere
	// below — every non-admin path pins UserID to the caller's own id (or, in
	// the project-scope widening, drops the pin entirely — never to another
	// specific user).
	projectScoped := q.GroupBy == "project" || q.HasProjectIDExact
	if projectScoped {
		member, err := s.memberProjectIDs(ctx, principal.UserID)
		if err == nil {
			if q.HasProjectIDExact {
				// Drill-down into one project (design spec §8): member of P -> full
				// visibility of P's rows (no user pin); P=="" (the no-project
				// bucket) is never in the member set, so it naturally falls through
				// to the own-rows fallback below, matching "a non-member sees only
				// their own P-rows".
				if member[q.ProjectIDExact] {
					q.ScopeAll = true
					q.UserID = ""
					return
				}
			} else {
				// Top-level group-by-project (no exact filter): scope to every
				// member project, never wider. A caller who is a member of ZERO
				// projects gets a non-nil EMPTY ProjectIDs, which both stores
				// enforce as "match zero rows" (never falls back to all-scope).
				q.ScopeAll = true
				q.UserID = ""
				q.ProjectIDs = sortedProjectIDs(member)
				return
			}
		}
		// Fail-open on a memberProjectIDs store error, or "not a member of the
		// filtered project": fall through to the own-rows pin below — the
		// project-scope widening NEVER activates on an error (never accidentally
		// broaden visibility because a dependency failed).
	}
	q.ScopeAll = false
	q.UserID = principal.UserID
}

// sortedProjectIDs returns the keys of a project-membership set in a stable
// sorted order, so Query.ProjectIDs (and thus the SQL IN-list's
// positional args) is deterministic.
func sortedProjectIDs(member map[string]bool) []string {
	out := make([]string, 0, len(member))
	for id := range member {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func (s *Service) Dashboard(ctx context.Context, token auth.Token) DashboardResponse {
	now := s.clock().UTC()
	cutoff := now.Add(-24 * time.Hour)
	events := s.usage.ByUser(token.UserID)
	latencies := make([]int64, 0)
	requests := 0
	tokens := 0
	nonTokenRequests := 0
	for _, event := range events {
		if event.CreatedAt.Before(cutoff) {
			continue
		}
		requests++
		tokens += event.TotalTokens
		if event.BillingUnit != usage.BillingUnitTokens {
			nonTokenRequests++
		}
		latencies = append(latencies, event.LatencyMS)
	}
	healthyHosts := "mock"
	routes := []RouteDTO{{Model: "qwen-coder", Provider: "mock", Host: "mock-host", Status: "active"}}
	if s.routes != nil {
		healthyHosts, routes = s.dashboardRouteData(ctx, token)
	}
	return DashboardResponse{
		Metrics: DashboardMetrics{
			Requests24h:         requests,
			Tokens24h:           tokens,
			NonTokenRequests24h: nonTokenRequests,
			HealthyHosts:        healthyHosts,
			LatencyP95MS:        percentile95(latencies),
		},
		Routes: routes,
	}
}

// Models returns the offered-model listing for the portal chat picker, the LM
// Studio /api/v1/models list and the service allowlist check
// (validateServiceAllowedModels): hidden/locked models are SUPPRESSED from the
// standalone listing (active groups are still added). Each model's flavors are
// the ones dispatch serves it under (routing.MappingServesAPIFlavor); a model
// that no flavor serves is still listed, with [].
func (s *Service) Models(ctx context.Context, token auth.Token) ModelsResponse {
	return s.modelsResponse(ctx, token, true)
}

// ManageModels returns the UNSUPPRESSED offered-model listing for the admin
// management surface (the ModelList visibility editor + the ModelGroupSection
// member picker): every active gateway model is INCLUDED regardless of its
// model_settings.visibility (each carries its Visibility so a hidden/locked
// model can be reverted or added to a group), plus the active groups. It never
// feeds the inference /v1/models list or the chat picker.
func (s *Service) ManageModels(ctx context.Context, token auth.Token) ModelsResponse {
	return s.modelsResponse(ctx, token, false)
}

// modelsResponse builds the offered-model listing. When suppress is true the
// hidden/locked models are dropped from the standalone listing (Models(); the
// inference/chat path); when false they are retained (ManageModels(); the admin
// management path). Group additions and the Visibility/IsGroup fields are
// unconditional in both modes.
func (s *Service) modelsResponse(ctx context.Context, token auth.Token, suppress bool) ModelsResponse {
	if s.routes != nil {
		// suppress==true is exactly the two usage-facing callers (Models()) —
		// apply the resource-group provisioning visibility filter (Resource
		// Groups Phase 2) there. suppress==false is ManageModels(), the admin
		// management surface, which stays UNFILTERED by design.
		fetch := s.activeMappingViews
		if suppress {
			fetch = func(ctx context.Context) ([]mappingView, error) { return s.visibleMappingViews(ctx, token) }
		}
		if views, err := fetch(ctx); err == nil {
			// One batch capability read for every mapping this response is about
			// to fold over -- the vision AND-fold below needs each mapping's
			// "vision" row, and a per-mapping MappingCapabilities call here would
			// turn this single-pass loop back into an N+1 (this same guard is why
			// Service.ModelServers uses the identical batch call; see its own
			// doc-comment). Best-effort: a store error degrades every mapping's
			// capabilities to empty, which folds to visionOn==false everywhere --
			// fail-closed, never fail-open.
			mappingIDs := make([]string, len(views))
			for i, view := range views {
				mappingIDs[i] = view.mapping.ID
			}
			capsByMapping, capErr := s.routes.MappingCapabilitiesForMappings(ctx, mappingIDs)
			if capErr != nil {
				// LOUDLY: this degrade withholds vision, image, image_edit,
				// speech, transcription, embedding AND rerank from EVERY model in
				// the listing gateway-wide (the folds below AND a missing row in as
				// false for each) and leaves every role to its runtime type alone
				// (a model whose role a verdict established reads as its type's
				// role, or "other"), which the portal renders as a perfectly normal page
				// whose image-ATTACH affordance (gated on vision),
				// image-GENERATION affordance (gated on image), speech-synthesis
				// affordance (gated on speech) and transcription affordance
				// (gated on transcription) are simply all gone -- a fail-closed
				// outage with no diagnostic trail unless it is logged. Every
				// sibling best-effort read in this package logs for exactly
				// that reason.
				slog.Warn("portal: models-listing capability read failed; vision, image, image_edit, speech, transcription, embedding and rerank withheld for every model, and every role falls back to its runtime type",
					"mappings", len(mappingIDs), "err", capErr)
				capsByMapping = nil
			}
			// Reasoning levels for the same mappings, one batch read too.
			// Best-effort and FAIL-CLOSED: a store error leaves the map empty, so
			// every covered mapping reads as having no levels and no model
			// advertises any.
			reasoningRows, rErr := s.routes.MappingReasoningForMappings(ctx, mappingIDs)
			reasoningRowsRead := rErr == nil
			if rErr != nil {
				slog.Warn("portal: models-listing reasoning read failed; reasoning levels withheld for every model",
					"mappings", len(mappingIDs), "err", rErr)
				reasoningRows = nil
			}
			// The voices cache for the same mappings, in one batch read too (no
			// per-mapping N+1), for speech_clone_voices below. Best-effort and
			// FAIL-CLOSED like the capability read: a store error leaves
			// hasVoicesByMapping empty, so every clone mapping reads as having no
			// presets and every clone model stays hidden from the chat picker
			// rather than being offered on voices nobody could confirm.
			hasVoicesByMapping := make(map[string]bool, len(mappingIDs))
			voiceRows, voiceErr := s.routes.ModelMappingCacheForMappings(ctx, mappingIDs, routing.ModelMappingCacheVoices)
			if voiceErr != nil {
				slog.Warn("portal: models-listing voices cache read failed; clone speech models stay hidden from the chat picker",
					"mappings", len(mappingIDs), "err", voiceErr)
			}
			for id, rows := range voiceRows {
				// An undecodable row reads as no presets: not a preset clone.
				if names, err := routing.VoiceNamesFromCacheRows(rows); err == nil && len(names) > 0 {
					hasVoicesByMapping[id] = true
				}
			}
			// The fold below asks each mapping exactly TWO single-row capability
			// questions (vision and image), so both rows are picked out here, keyed
			// by mapping id, rather than by keying that mapping's whole row set by
			// name inside the loop -- a map allocated per mapping to answer two
			// lookups. A mapping with no such row is simply absent, which is
			// what the fold reads as "not capable" (see below). The third question,
			// image_edit, is DERIVED from two rows (see imageEditOn) and so reads
			// the whole row set through routing.ImpliedImageEdit instead.
			visionRows := capabilityRowsFor(capsByMapping, routing.CapabilityVision)
			// The image flag is imageFlagsByName, the one image fold the
			// unknown-model redirect asks too (ModelOffering.Capable). Unlike
			// vision it also takes the mapping's route: the verdict alone does
			// not make the images endpoint serve a model, so a mapping that
			// fails the openai_images flavor half ANDs in as false -- see
			// viewServesImages. idx is this listing's one runtime-spec read,
			// shared by the image fold and the flavor fold below.
			idx := s.runtimeSpecIndexForViews(ctx, views)
			imageOn := imageFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilityImage), idx)
			// image_edit is imageEditFlagsByName, the one edit fold the
			// unknown-model redirect asks too. Unlike image it reads each
			// mapping's WHOLE row set, not one picked row: the verdict is
			// routing.ImpliedImageEdit (image:yes and no image_edit:no), the
			// same function the routing gate reads.
			imageEditOn := imageEditFlagsByName(views, capsByMapping, idx)
			// speech is speechFlagsByName, the one speech fold the unknown-model
			// redirect asks too (ModelOffering.Capable): the (speech, yes)
			// verdict and the openai_audio flavor half, read from the same
			// capability batch and the same runtime-spec index as the image folds,
			// so the flag costs no further store read.
			speechOn := speechFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilitySpeech), idx)
			decisionOn := decisionFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilityDecision), capabilityRowsFor(capsByMapping, routing.CapabilityDecisionOpenAI), idx, token.DecisionsEmulation)
			decisionOpenAIOn := decisionOpenAIFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilityDecisionOpenAI), idx)
			// transcription is transcriptionFlagsByName, speech's twin and the one
			// transcription fold the redirect asks too: the (transcription, yes)
			// verdict and the same openai_audio flavor half, from the same
			// capability batch and runtime-spec index, so it costs no further
			// store read either.
			transcriptionOn := transcriptionFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilityTranscription), idx)
			// speech_clone is speechCloneFlagsByName, the INVERSE of the speech
			// fold: it marks a clone-task speech model the chat picker hides (#252),
			// an OR across the name's mappings, read from the same capability batch
			// and runtime-spec index as the folds above. It gates NO route -- Speech
			// stays the authority for /v1/audio/speech and the redirect -- so it has
			// no ModelOffering.Capable twin.
			speechCloneRows := capabilityRowsFor(capsByMapping, routing.CapabilitySpeechClone)
			speechCloneOn := speechCloneFlagsByName(views, speechCloneRows, idx)
			// speech_clone_voices is speechCloneVoicesByName, speech_clone's
			// counterpart in the OFFER direction: a fail-closed AND ("no clone
			// mapping of this name lacks preset voices"), the voices cache read
			// above and the same clone rows and runtime-spec index. It gates NO
			// route either.
			speechCloneVoicesOn := speechCloneVoicesByName(views, speechCloneRows, hasVoicesByMapping, idx)
			// embedding and rerank are verdictYesFlagsByName over the same
			// capability batch: a plain fail-closed AND of the (capability, yes)
			// verdict, with no flavor half and no runtime-spec read, because the
			// gateway serves no endpoint for either and so has no flavor to gate.
			// Neither is a ModelOffering.Capable fold (nothing requires them).
			embeddingOn := verdictYesFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilityEmbedding))
			rerankOn := verdictYesFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilityRerank))
			// speech_voice_design is the same plain fail-closed AND: an
			// operator-set refinement of speech that gates no route.
			speechVoiceDesignOn := verdictYesFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilitySpeechVoiceDesign))
			// role is roleByName: routing.DeriveRole per mapping from the same
			// capability batch and runtime-spec index, reconciled per name. NOT an
			// AND, and not fail-closed: see ModelDTO.Role.
			roleOn := roleByName(views, capsByMapping, idx)
			// reasoningOn is reasoningByName: the intersection of the covered
			// mappings' levels, fail-closed. A name with none is absent.
			reasoningOn := reasoningByName(views, reasoningRows, reasoningRowsRead, idx)
			// Each model's flavors are the ones dispatch serves it under
			// (routing.MappingServesAPIFlavor), from perNameFlavors, the fold
			// flavorSetsFromViews applies for /v1/models too. Every model keeps
			// its key, so one that no flavor serves is still listed, with [].
			flavors := perNameFlavors(views, idx, servedFlavorRule(token.DecisionsEmulation))
			// loadedOn: gateway model name -> set of server names where a mapping's
			// upstream (app) model name is currently reported loaded.
			loadedOn := make(map[string]map[string]struct{})
			// offeredOn: gateway model name -> set of server NAMES that offer it (an active
			// mapping on an active + reachable app). Server names mirror loadedOn.
			offeredOn := make(map[string]map[string]struct{})
			// contextSizeOn: gateway model name -> MIN known (>0) mapping context_size; 0 = unknown.
			contextSizeOn := make(map[string]int)
			// visionOn: gateway model name -> AND of the "vision" capability row's
			// verdict across ALL of the model's offering mappings; fail-closed (a
			// model starts true on first sight and only ever gets AND'd down, never
			// up). A row whose Verdict is CapabilityYes is the only thing that
			// counts as capable: a "no" row AND a MISSING row (never probed) both
			// AND in as false, unchanged from the pre-row-table bool's behaviour --
			// see routing.CapabilityRow's doc-comment on why "unknown" is a row's
			// absence rather than a third verdict.
			visionOn := make(map[string]bool)
			// One pass over the views derives the loaded-state and the rest of
			// the per-model data. visionOn tests its own keys for first sight:
			// flavors already holds every name before the loop starts.
			for _, view := range views {
				name := view.mapping.GatewayModelName
				if _, ok := visionOn[name]; !ok {
					visionOn[name] = true
				}
				if _, ok := offeredOn[name]; !ok {
					offeredOn[name] = make(map[string]struct{})
				}
				offeredOn[name][view.server.Name] = struct{}{}
				visionOn[name] = visionOn[name] && visionRows[view.mapping.ID].Verdict == routing.CapabilityYes
				if cs := view.mapping.ContextSize; cs > 0 {
					if cur, ok := contextSizeOn[name]; !ok || cs < cur {
						contextSizeOn[name] = cs
					}
				}
				if s.loadedModels != nil && view.mapping.AppModelName != "" {
					for _, loaded := range s.loadedModels.LoadedAppModels(view.app.ID, view.server.ID) {
						if loaded == view.mapping.AppModelName {
							if _, ok := loadedOn[name]; !ok {
								loadedOn[name] = make(map[string]struct{})
							}
							loadedOn[name][view.server.Name] = struct{}{}
							break
						}
					}
				}
			}
			// Per-model visibility from model_settings (default "shown" when no row).
			visibility := make(map[string]string)
			if settings, sErr := s.routes.ModelSettings(ctx); sErr == nil {
				for _, st := range settings {
					if st.Visibility != "" {
						visibility[st.GatewayModelName] = st.Visibility
					}
				}
			}
			// Model-group offering overlay (spec §4a/§4b): add active groups as
			// synthetic models, and drop hidden/locked models from the standalone
			// listing. Fails open (proceed without the overlay) on a store error.
			isGroup := make(map[string]struct{})
			// preSuppress mirrors flavorSetsFromViews's own preSuppress: the
			// per-name flavor set BEFORE any suppression, so the override-alias
			// overlay below can have an alias inherit a hidden/locked target's
			// flavors (see applyOverrideAliases's doc comment). Snapshotted here,
			// before the hidden/locked deletion and the group entries just below;
			// each group's flavors are folded in unconditionally as it is built,
			// exactly like flavorSetsFromViews does.
			preSuppress := make(map[string]map[string]struct{}, len(flavors))
			for name, f := range flavors {
				preSuppress[name] = f
			}
			// overlayLoaded records that the group/visibility overlay below was
			// available. The listing fails open without it (no groups, no
			// hidden/locked suppression), but the generated Claude aliases must
			// not: with visibility unknown they cannot tell a hidden model from a
			// shown one (see claudeAliasesFromListing).
			overlayLoaded := false
			if entries, suppressSet, gErr := s.modelGroupOverlay(ctx, flavors); gErr == nil {
				overlayLoaded = true
				// A group is "loaded" iff its highest-priority OFFERABLE member is
				// loaded -- except for a loaded_only group, where ANY loaded member
				// is what will actually be served, so any of them makes it loaded
				// (LoadedOn is then the union of those members' servers). Capture
				// that BEFORE suppressing hidden/locked names — a hidden member is
				// still a full group member.
				groupLoaded := make(map[string]map[string]struct{}, len(entries))
				for _, e := range entries {
					if len(e.OrderedOfferableMembers) == 0 {
						continue
					}
					if e.LoadedOnly {
						union := make(map[string]struct{})
						for _, member := range e.OrderedOfferableMembers {
							for srv := range loadedOn[member] {
								union[srv] = struct{}{}
							}
						}
						if len(union) > 0 {
							groupLoaded[e.Name] = union
						}
						continue
					}
					if servers := loadedOn[e.OrderedOfferableMembers[0]]; len(servers) > 0 {
						groupLoaded[e.Name] = servers
					}
				}
				// A group is "offered on" the UNION of its offerable members' servers.
				// Captured before suppression — a hidden member is still a full group member.
				groupOffered := make(map[string]map[string]struct{}, len(entries))
				for _, e := range entries {
					union := make(map[string]struct{})
					for _, member := range e.OrderedOfferableMembers {
						for srv := range offeredOn[member] {
							union[srv] = struct{}{}
						}
					}
					if len(union) > 0 {
						groupOffered[e.Name] = union
					}
				}
				// A group's context_size is the MIN known (>0) context_size across its
				// offerable members (same conservative rule as a plain model, applied
				// over the member set). Captured before suppression, mirroring groupOffered.
				groupContext := make(map[string]int, len(entries))
				for _, e := range entries {
					minContext := 0
					for _, member := range e.OrderedOfferableMembers {
						if cs := contextSizeOn[member]; cs > 0 && (minContext == 0 || cs < minContext) {
							minContext = cs
						}
					}
					if minContext > 0 {
						groupContext[e.Name] = minContext
					}
				}
				// A group's vision, image, image_edit, speech and transcription flags
				// are the AND of its offerable members' flags (same fail-closed rule
				// as a plain model); an EMPTY offerable member set is false
				// (fail-closed — never claim a capability on a group with nothing to
				// serve it). speech_clone is the one exception: it is the OR
				// (groupCapabilityFlagsOr), because it HIDES rather than serves (#252),
				// so one clone member hides the group.
				// Captured before suppression, mirroring groupOffered/groupContext.
				groupVision := groupCapabilityFlags(entries, visionOn)
				groupImage := groupCapabilityFlags(entries, imageOn)
				groupImageEdit := groupCapabilityFlags(entries, imageEditOn)
				groupSpeech := groupCapabilityFlags(entries, speechOn)
				groupDecision := groupCapabilityFlags(entries, decisionOn)
				groupTranscription := groupCapabilityFlags(entries, transcriptionOn)
				groupSpeechClone := groupCapabilityFlagsOr(entries, speechCloneOn)
				// speech_clone_voices is the AND again (it OFFERS, so one member
				// without presets keeps the whole group hidden).
				groupSpeechCloneVoices := groupCapabilityFlags(entries, speechCloneVoicesOn)
				// embedding and rerank are the AND again, like every serve-style flag.
				groupEmbedding := groupCapabilityFlags(entries, embeddingOn)
				groupRerank := groupCapabilityFlags(entries, rerankOn)
				// speech_voice_design OFFERS a composer field, so it is the AND too.
				groupSpeechVoiceDesign := groupCapabilityFlags(entries, speechVoiceDesignOn)
				// A group's role is the best-ranked role of its offerable members.
				groupRole := groupRoleByName(entries, roleOn)
				// A group's reasoning is the intersection of its offerable members'.
				groupReasoning := groupReasoningByName(entries, reasoningOn)
				// Suppress hidden/locked models from the standalone listing (the
				// inference/chat path). The admin management path (suppress==false)
				// retains them so they stay editable / group-addable.
				if suppress {
					for name := range suppressSet {
						delete(flavors, name)
						delete(loadedOn, name)
					}
				}
				// Add the group synthetic models (name → union flavors + top-member
				// loaded state) so the shared assembly below renders them uniformly.
				// In the suppressed path (Models(); inference/chat) a hidden/locked
				// group is dropped from the standalone listing, mirroring a non-shown
				// MODEL; the admin management path (suppress==false; ManageModels())
				// retains it so a hidden/locked group stays visible + revertible. Its
				// per-name Visibility on the DTO is filled below from the settings map.
				for _, e := range entries {
					// A group name is an override target like any model name, so it
					// belongs in preSuppress even when the group itself is not offered
					// (mirrors flavorSetsFromViews's identical unconditional add).
					preSuppress[e.Name] = e.Flavors
					if suppress && e.Visibility != "shown" {
						continue
					}
					flavors[e.Name] = e.Flavors
					if servers := groupOffered[e.Name]; servers != nil {
						offeredOn[e.Name] = servers
					}
					if servers := groupLoaded[e.Name]; servers != nil {
						loadedOn[e.Name] = servers
					}
					if cs := groupContext[e.Name]; cs > 0 {
						contextSizeOn[e.Name] = cs
					}
					visionOn[e.Name] = groupVision[e.Name]
					imageOn[e.Name] = groupImage[e.Name]
					imageEditOn[e.Name] = groupImageEdit[e.Name]
					speechOn[e.Name] = groupSpeech[e.Name]
					decisionOn[e.Name] = groupDecision[e.Name]
					transcriptionOn[e.Name] = groupTranscription[e.Name]
					speechCloneOn[e.Name] = groupSpeechClone[e.Name]
					speechCloneVoicesOn[e.Name] = groupSpeechCloneVoices[e.Name]
					embeddingOn[e.Name] = groupEmbedding[e.Name]
					rerankOn[e.Name] = groupRerank[e.Name]
					speechVoiceDesignOn[e.Name] = groupSpeechVoiceDesign[e.Name]
					roleOn[e.Name] = groupRole[e.Name]
					if rs, ok := groupReasoning[e.Name]; ok {
						reasoningOn[e.Name] = rs
					} else {
						delete(reasoningOn, e.Name)
					}
					isGroup[e.Name] = struct{}{}
				}
			}
			// Per-token override aliases (Task 4b): the same overlay
			// flavorSetsFromViews applies for /v1/models and the Anthropic
			// listing, reused here rather than reimplemented so the rules cannot
			// drift between the two paths. USAGE PATH ONLY -- suppress==true is
			// Models(), the listing a token's override rules are meant to shape;
			// suppress==false is ManageModels(), the admin surface showing the
			// system's real models, which must never be filled with one token's
			// aliases. A token without override rules is unaffected either way:
			// applyOverrideAliases is a no-op on an empty rule set.
			//
			// The token's GENERATED Claude aliases (its claude_model_aliases
			// setting) ride the same usage-only gate. They are derived FIRST, from
			// flavors as it stands here, still ALIAS-FREE (the group overlay and
			// the hidden/locked suppression are done, no manual alias has been
			// added and no target hidden yet), and offered AFTER the manual
			// overlay, in addition to their targets. A token without the setting,
			// and ManageModels(), get none.
			//
			// The principal's vendor model set is read ONCE here and feeds both the
			// alias derivation (vendor-shadow exclusion, reserved names) and the owner
			// overlay below, so a listing costs one vendor store read. The overlay
			// takes the set as it is (a failed read just overlays fewer rows: the
			// listing fails open), the derivation also takes vendorLoaded and fails
			// closed when the set is incomplete.
			var (
				generated map[string]claudeAlias
				vendor    map[string]map[string]struct{}
			)
			if suppress {
				var (
					diagnostics  []string
					vendorLoaded bool
				)
				vendor, vendorLoaded = s.vendorModelFlavorSets(ctx, token)
				generated, diagnostics = claudeAliasesFromListing(token, flavors, preSuppress, vendor, overlayLoaded, vendorLoaded)
				logClaudeAliasDiagnostics(diagnostics)
				applyOverrideAliases(flavors, preSuppress, token.ModelOverrideRules)
				// An alias name added to the flavor map still needs the target's
				// OTHER listing data (loaded state, offered-on count, context size,
				// vision/image/image_edit/speech/transcription, and whether the
				// target is itself a model GROUP) copied over under the alias name -- the alias entry is
				// meant to look exactly like its target's row, just filed under a
				// different name (this is a display, not a leak: the alias really
				// does route to this target). Models and groups share one
				// namespace, so a target naming a group is legitimate, and an alias
				// onto one really does fail over across the group's members, so
				// IsGroup must say so too, or the alias would understate what it
				// does.
				inheritTargetRow := func(name, target string) {
					if servers, ok := loadedOn[target]; ok {
						loadedOn[name] = servers
					}
					if servers, ok := offeredOn[target]; ok {
						offeredOn[name] = servers
					}
					if cs, ok := contextSizeOn[target]; ok {
						contextSizeOn[name] = cs
					}
					if v, ok := visionOn[target]; ok {
						visionOn[name] = v
					}
					if v, ok := imageOn[target]; ok {
						imageOn[name] = v
					}
					if v, ok := imageEditOn[target]; ok {
						imageEditOn[name] = v
					}
					if v, ok := speechOn[target]; ok {
						speechOn[name] = v
					}
					if v, ok := decisionOn[target]; ok {
						decisionOn[name] = v
					}
					if v, ok := transcriptionOn[target]; ok {
						transcriptionOn[name] = v
					}
					if v, ok := speechCloneOn[target]; ok {
						speechCloneOn[name] = v
					}
					if v, ok := speechCloneVoicesOn[target]; ok {
						speechCloneVoicesOn[name] = v
					}
					if v, ok := embeddingOn[target]; ok {
						embeddingOn[name] = v
					}
					if v, ok := rerankOn[target]; ok {
						rerankOn[name] = v
					}
					if v, ok := speechVoiceDesignOn[target]; ok {
						speechVoiceDesignOn[name] = v
					}
					if v, ok := roleOn[target]; ok {
						roleOn[name] = v
					}
					if v, ok := reasoningOn[target]; ok {
						reasoningOn[name] = v
					} else {
						delete(reasoningOn, name)
					}
					if _, ok := isGroup[target]; ok {
						isGroup[name] = struct{}{}
					}
				}
				// Checking flavors[name] reuses applyOverrideAliases's own decision
				// of which aliases actually got added (Offer set AND the target
				// existed in preSuppress) instead of re-deriving it here.
				for name, rule := range token.ModelOverrideRules {
					if !rule.Offer {
						continue
					}
					if _, ok := flavors[name]; !ok {
						continue
					}
					inheritTargetRow(name, rule.To)
				}
				// A generated alias row is its target's row filed under the alias
				// id: same flavors (from preSuppress), same row data. Only the
				// final DTO below gives it its own OriginalModelID and label.
				applyGeneratedClaudeAliases(flavors, preSuppress, generated)
				for aliasID, alias := range generated {
					if _, ok := flavors[aliasID]; ok {
						inheritTargetRow(aliasID, alias.OriginalID)
					}
				}
			}
			// Vendor overlay: fold in the principal's vendor-account models (its own
			// and the ones shared with it, Milestone 3 and #183) so the chat picker
			// and /api/v1/models show exactly what
			// resolveVendorAccount will dispatch for them. USAGE PATH ONLY --
			// suppress==true is Models() (the picker / inference discovery); the
			// admin management surface (ManageModels(), suppress==false) shows the
			// system's real models and must not be filled with one principal's
			// personal vendor models. A vendor model name that coincides with an
			// existing one is unioned into that row (deduped); a vendor-only name
			// gets a fresh row that the assembly below renders with the zero listing
			// data (not loaded, offered-on 0, context unknown), Visibility "shown".
			if suppress {
				// The vendor decision models' Decision/DecisionOpenAI flags come from
				// their route, not from a mapping's capability rows.
				overlayVendorDecisionFlags(decisionOn, decisionOpenAIOn, vendor)
				overlayVendorModels(flavors, vendor)
			}
			ids := make([]string, 0, len(flavors))
			for id := range flavors {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			out := make([]ModelDTO, 0, len(ids))
			for _, id := range ids {
				dto := ModelDTO{ID: id, DisplayName: listingLabel(id), Flavors: sortedFlavorSet(flavors[id]), Visibility: "shown"}
				if alias, ok := generated[id]; ok {
					// A generated Claude alias row: the target's own label (never a
					// Claude model name) and the real gateway id it resolves to. No
					// other row ever carries original_model_id.
					dto.DisplayName = alias.DisplayName
					dto.OriginalModelID = alias.OriginalID
				}
				if servers := loadedOn[id]; len(servers) > 0 {
					dto.Loaded = true
					dto.LoadedOn = sortedStringSet(servers)
				}
				dto.OfferedOnCount = len(offeredOn[id])
				dto.ContextSize = contextSizeOn[id]
				dto.Vision = visionOn[id]
				dto.Image = imageOn[id]
				dto.ImageEdit = imageEditOn[id]
				dto.Speech = speechOn[id]
				dto.Decision = decisionOn[id]
				dto.DecisionOpenAI = decisionOpenAIOn[id]
				dto.Transcription = transcriptionOn[id]
				dto.SpeechClone = speechCloneOn[id]
				dto.SpeechCloneVoices = speechCloneVoicesOn[id]
				dto.Embedding = embeddingOn[id]
				dto.Rerank = rerankOn[id]
				dto.SpeechVoiceDesign = speechVoiceDesignOn[id]
				dto.Role = string(roleOrOther(roleOn[id]))
				if rs, ok := reasoningOn[id]; ok {
					dto.Reasoning = &ModelReasoningDTO{Levels: append([]string{}, rs.Levels...), Default: rs.Default}
				}
				if v, ok := visibility[id]; ok {
					dto.Visibility = v
				}
				if _, ok := isGroup[id]; ok {
					dto.IsGroup = true
				}
				out = append(out, dto)
			}
			return ModelsResponse{Data: out}
		}
	}
	out := make([]ModelDTO, 0, len(seedModelNames))
	for _, name := range seedModelNames {
		out = append(out, ModelDTO{ID: name, DisplayName: name, Flavors: seedFlavorsSorted(), Visibility: "shown", Role: string(routing.RoleOther)})
	}
	return ModelsResponse{Data: out}
}

// capabilityRowsFor picks one capability's row out of a batch capability read
// (routing.Store.MappingCapabilitiesForMappings), keyed by mapping id. A
// mapping without such a row is absent, which every fold reads as "not
// capable".
func capabilityRowsFor(capsByMapping map[string][]routing.CapabilityRow, capability string) map[string]routing.CapabilityRow {
	out := make(map[string]routing.CapabilityRow, len(capsByMapping))
	for mappingID, rows := range capsByMapping {
		for _, row := range rows {
			if row.Capability == capability {
				out[mappingID] = row
				break
			}
		}
	}
	return out
}

// imageFlagsByName is THE image fold: per gateway model name among views,
// whether the images endpoint would serve it. It backs the listing's
// ModelDTO.Image and the unknown-model redirect's ModelOffering.Capable, so the
// two can never disagree about which model generates images. idx supplies each
// mapping's runtime spec (runtimeSpecIndex) and must cover every view.
//
// A name carries the image capability only when EVERY one of its mappings has
// an image=yes verdict (imageRows, keyed by mapping id) AND would pass both
// flavor stages of an image request (viewServesImages). It is fail-closed: a
// "no" row and a MISSING row (never probed) both AND in as false -- see
// routing.CapabilityRow on why "unknown" is a row's absence -- and a name
// starts true on its first mapping and is only ever ANDed down, never up.
// Image is independent of vision: a generator that accepts no image input is
// image=true, vision=false.
func imageFlagsByName(views []mappingView, imageRows map[string]routing.CapabilityRow, idx runtimeSpecIndex) map[string]bool {
	return foldMappingFlags(views, func(view mappingView) bool {
		return imageRows[view.mapping.ID].Verdict == routing.CapabilityYes && viewServesImages(view, idx)
	})
}

// imageEditFlagsByName is THE image-edit fold, the sibling of imageFlagsByName:
// per gateway model name among views, whether the composer may offer an edit
// of it. It backs the listing's ModelDTO.ImageEdit and the unknown-model
// redirect's ModelOffering.Capable for an edit, so the two cannot disagree.
//
// Each mapping's verdict is routing.ImpliedImageEdit over its WHOLE row set
// (capsByMapping, keyed by mapping id) -- the one function the routing gate
// reads too, so the composer never offers what the gate refuses. This fold is
// not a second copy of that rule; do not inline it here. The edits endpoint
// shares the openai_images flavor with generations, so a mapping must also
// pass viewServesImages, exactly as the image fold requires.
//
// Fail-closed, and ANDed across a name's mappings like every capability fold
// here: a name starts true on its first mapping and is only ever ANDed down.
// That makes it STRICTER than the gate, which is a per-candidate any-of: a
// model on one server that opted out of edit and one that did not is served
// by the gate and advertised false here, the safe direction. A nil
// capsByMapping (a failed capability read) folds every name to false.
func imageEditFlagsByName(views []mappingView, capsByMapping map[string][]routing.CapabilityRow, idx runtimeSpecIndex) map[string]bool {
	return foldMappingFlags(views, func(view mappingView) bool {
		return routing.ImpliedImageEdit(capsByMapping[view.mapping.ID]) && viewServesImages(view, idx)
	})
}

// speechFlagsByName is THE speech fold, the speech twin of imageFlagsByName:
// per gateway model name among views, whether the speech endpoint would serve
// it. It backs the listing's ModelDTO.Speech and the unknown-model redirect's
// ModelOffering.Capable for a request that requires routing.CapabilitySpeech
// (capableNames), so the two can never disagree about which model synthesises
// speech. idx supplies each mapping's runtime spec (runtimeSpecIndex) and must
// cover every view.
//
// This is the gate behind "openai_audio is offered only behind a speech
// verdict": a name carries the speech capability only when EVERY one of its
// mappings has a (speech, yes) verdict (speechRows, keyed by mapping id) AND
// would pass both flavor stages of a speech request (viewServesAudio). It is
// fail-closed exactly as imageFlagsByName is: a "no" row and a MISSING row
// (never probed) both AND in as false, and a name starts true on its first
// mapping and is only ever ANDed down, never up. Speech is independent of
// every other capability: an image=yes or vision=yes verdict never makes a
// model a speech candidate.
func speechFlagsByName(views []mappingView, speechRows map[string]routing.CapabilityRow, idx runtimeSpecIndex) map[string]bool {
	return foldMappingFlags(views, func(view mappingView) bool {
		return speechRows[view.mapping.ID].Verdict == routing.CapabilityYes && viewServesAudio(view, idx)
	})
}

// decisionFlagsByName is speechFlagsByName's decision twin: a name carries the
// decision capability only when EVERY one of its mappings has a System One
// route (routing.EffectiveSystemOneRoute, ADR-100) over its (decision, yes)
// verdict (decisionRows, keyed by mapping id) and its decision_openai verdict
// (openAIRows, counted only where viewDecisionOpenAI allows it) that is neither
// absent nor disabled, AND POST /v1/systemone serves it (viewServesSystemOne:
// the decisions flavor half and the effective systemone mode not disabled).
// Fail-closed, independent of every other capability. It backs
// ModelDTO.Decision, GET /v1/systemone/models and the /v1/systemone redirect's
// ModelOffering.Capable.
//
// An emulate route (a stored systemone_mode emulate on a
// routing.DecisionEmulationCapableKind, #380) needs no verdict and counts only
// when emulationAllowed (the token's decisions_emulation opt-in): for any other
// token the mapping has no System One route.
func decisionFlagsByName(views []mappingView, decisionRows, openAIRows map[string]routing.CapabilityRow, idx runtimeSpecIndex, emulationAllowed bool) map[string]bool {
	return foldDecisionViews(views, decisionRows, openAIRows, idx, func(view mappingView, decision, openAI bool) bool {
		if !viewServesSystemOne(view, idx, emulationAllowed) {
			return false
		}
		route, ok := routing.EffectiveSystemOneRoute(idx.kind(view), idx.effective(view).SystemOneMode, decision, openAI)
		return ok && route != routing.EndpointModeDisabled && (route != routing.EndpointModeEmulate || emulationAllowed)
	})
}

// foldDecisionViews is the one loop behind the three decision folds
// (decisionFlagsByName, decisionOpenAIFlagsByName, anyDecisionFlagsByName):
// foldMappingFlags over views with, per view, its decision verdict (a yes in
// decisionRows, keyed by mapping id) and its decision_openai verdict (a yes in
// openAIRows that counts for the view's kind, viewDecisionOpenAI), handed to
// the per-fold predicate that says what the endpoint additionally needs. A nil
// rows map reads as no verdict.
func foldDecisionViews(views []mappingView, decisionRows, openAIRows map[string]routing.CapabilityRow, idx runtimeSpecIndex, ok func(view mappingView, decision, openAI bool) bool) map[string]bool {
	return foldMappingFlags(views, func(view mappingView) bool {
		return ok(view, decisionRows[view.mapping.ID].Verdict == routing.CapabilityYes, viewDecisionOpenAI(view, openAIRows, idx))
	})
}

// viewServesSystemOne is viewHasAPIFlavorFailClosed for POST /v1/systemone:
// the mapping passes routing.MappingServesDecisionEndpoint for the systemone
// endpoint under its effective flavors and mode (the verdict-free half of the
// route; decisionFlagsByName adds the verdicts), and an application whose spec
// read failed passes nothing, since the unreadable spec may disable it.
// emulationAllowed is the token's decisions_emulation opt-in, without which an
// emulate route serves nothing.
func viewServesSystemOne(view mappingView, idx runtimeSpecIndex, emulationAllowed bool) bool {
	if _, failed := idx.failed[view.app.ID]; failed {
		return false
	}
	return routing.MappingServesDecisionEndpoint(view.app, idx.effective(view), routing.APIFlavorDecisions, emulationAllowed)
}

// decisionOpenAIFlagsByName is decisionFlagsByName's twin for the
// decision_openai verdict (the upstream serves /v1/decisions natively). The
// verdict counts only on a kind that can take a /v1/decisions passthrough
// (viewDecisionOpenAI), so a llama_cpp or vllm_sr mapping is never advertised
// for a route the gateway would not send it.
func decisionOpenAIFlagsByName(views []mappingView, rows map[string]routing.CapabilityRow, idx runtimeSpecIndex) map[string]bool {
	return foldDecisionViews(views, nil, rows, idx, func(view mappingView, _, openAI bool) bool {
		return openAI && viewHasAPIFlavorFailClosed(view, idx, routing.APIFlavorDecisions)
	})
}

// viewDecisionOpenAI reports whether view's decision_openai verdict counts: a
// yes row on a kind that is routing.DecisionsPassthroughCapableKind, judged on
// idx.kind (the effective spec type of a server_agent mapping with a spec, the
// application type otherwise). The resolver's candidate filter applies the
// same rule on the application type alone (it holds no spec before resolve),
// and the decisions handler refuses a passthrough to such a kind after
// resolve, so the listing never offers a route the gateway would not take.
func viewDecisionOpenAI(view mappingView, rows map[string]routing.CapabilityRow, idx runtimeSpecIndex) bool {
	return rows[view.mapping.ID].Verdict == routing.CapabilityYes && routing.DecisionsPassthroughCapableKind(idx.kind(view))
}

// anyDecisionFlagsByName folds the derived routing.CapabilityAnyDecision, the
// pre-resolve requirement of the two decision endpoints: every mapping of a
// name has a yes on decision OR decision_openai (counted only where
// viewDecisionOpenAI allows it), passes the decisions flavor half, and has a
// route for the endpoint asked (requestFlavor: decisions for POST /v1/systemone,
// openai_decisions for POST /v1/decisions) under its EFFECTIVE kind and modes
// (routing.DecisionRouteExists, the rule the resolver's candidate filter
// applies). An ordinary application's effective fields are its own; a
// server_agent mapping's are its spec's, which the portal knows where the
// resolver does not until after resolve. It backs ModelOffering.Capable for the
// two endpoints' unknown-model redirect, so the hint names only a model the
// resolver would accept.
//
// A mapping whose effective mode for the endpoint asked is emulate (#380) needs
// no verdict: it counts iff emulationAllowed (the token's decisions_emulation
// opt-in), its kind can emulate and it passes the flavor half, the rule the
// resolver's candidate filter applies to it.
func anyDecisionFlagsByName(views []mappingView, capsByMapping map[string][]routing.CapabilityRow, idx runtimeSpecIndex, requestFlavor string, emulationAllowed bool) map[string]bool {
	return foldDecisionViews(views, capabilityRowsFor(capsByMapping, routing.CapabilityDecision), capabilityRowsFor(capsByMapping, routing.CapabilityDecisionOpenAI), idx,
		func(view mappingView, decision, openAI bool) bool {
			if !viewHasAPIFlavorFailClosed(view, idx, routing.APIFlavorDecisions) {
				return false
			}
			eff := idx.effective(view)
			if mode, ok := routing.DecisionEndpointMode(requestFlavor, eff.SystemOneMode, eff.DecisionsMode); ok && mode == routing.EndpointModeEmulate {
				return emulationAllowed && routing.DecisionRouteExists(requestFlavor, idx.kind(view), eff.SystemOneMode, eff.DecisionsMode, false, false)
			}
			if !(decision || openAI) {
				return false
			}
			return routing.DecisionRouteExists(requestFlavor, idx.kind(view), eff.SystemOneMode, eff.DecisionsMode, decision, openAI)
		})
}

// transcriptionFlagsByName is THE transcription fold, speechFlagsByName's twin:
// per gateway model name among views, whether the transcription endpoint would
// serve it. It backs the listing's ModelDTO.Transcription and the unknown-model
// redirect's ModelOffering.Capable for a request that requires
// routing.CapabilityTranscription (capableNames), so the two can never disagree
// about which model transcribes audio. idx supplies each mapping's runtime spec
// (runtimeSpecIndex) and must cover every view.
//
// A name carries the transcription capability only when EVERY one of its
// mappings has a (transcription, yes) verdict (transcriptionRows, keyed by
// mapping id) AND would pass both flavor stages of a transcription request
// (viewServesAudio): transcription is the same openai_audio flavor as speech,
// so the flavor half is identical and only the verdict row differs. It is
// fail-closed exactly as speechFlagsByName is: a "no" row and a MISSING row
// (never probed) both AND in as false, and a name starts true on its first
// mapping and is only ever ANDed down, never up. Transcription is independent
// of every other capability: a speech=yes, image=yes or vision=yes verdict never
// makes a model a transcription candidate, and a pure-ASR model (transcription
// yes, speech no) folds transcription=true beside speech=false.
func transcriptionFlagsByName(views []mappingView, transcriptionRows map[string]routing.CapabilityRow, idx runtimeSpecIndex) map[string]bool {
	return foldMappingFlags(views, func(view mappingView) bool {
		return transcriptionRows[view.mapping.ID].Verdict == routing.CapabilityYes && viewServesAudio(view, idx)
	})
}

// speechCloneFlagsByName is the DELIBERATE INVERSE of speechFlagsByName. The
// speech, transcription and image folds are fail-closed ANDs that answer "would
// the endpoint serve EVERY mapping of this name?"; speech_clone answers the
// opposite question -- "is this a clone-task model the chat picker should HIDE?"
// (ModelDTO.SpeechClone, #252) -- so it is an OR across the name's mappings and
// fail-OPEN: true as soon as ANY offering mapping carries a (speech_clone, yes)
// verdict AND would serve a speech request (viewServesAudio, the same flavor half
// the speech fold reads), and false for a name whose mappings are all plain tts,
// never probed on this axis, or not audio-serving. The OR is the safe direction:
// if any mapping of a name is a clone model, a chat send to that name could route
// to it and fail, so the whole name is hidden. It does NOT gate a route -- Speech
// stays the authority for /v1/audio/speech and the unknown-model redirect, and a
// clone model remains a speech candidate for a bearer client that can supply a
// reference voice.
func speechCloneFlagsByName(views []mappingView, speechCloneRows map[string]routing.CapabilityRow, idx runtimeSpecIndex) map[string]bool {
	out := make(map[string]bool)
	for _, view := range views {
		name := view.mapping.GatewayModelName
		clone := speechCloneRows[view.mapping.ID].Verdict == routing.CapabilityYes && viewServesAudio(view, idx)
		out[name] = out[name] || clone
	}
	return out
}

// speechCloneVoicesByName is speechCloneFlagsByName's counterpart in the OFFER
// direction (ModelDTO.SpeechCloneVoices, #301): it answers "may the chat picker
// offer this clone-task model?", so it is a fail-closed AND across the name's
// mappings, NOT an OR. A mapping is "clone-unsafe" when it carries a
// (speech_clone, yes) verdict, would serve a speech request (viewServesAudio, the
// same two conditions speechCloneFlagsByName ORs over) AND has no preset voices
// cached (hasVoices, keyed by mapping id: absent, empty or undecodable all read
// false); the name folds true only when NO mapping is clone-unsafe. So a plain-tts
// mapping and a clone mapping with presets both fold true, and only a
// reference-only clone folds false -- which keeps a name mixing a preset clone and
// a reference-only clone hidden, since a chat send to it could route to the
// reference-only mapping and fail upstream. A name with no clone mapping folds
// true vacuously; the picker reads the flag only beside speech_clone, so that is
// harmless. Like speech_clone it gates NO route.
func speechCloneVoicesByName(views []mappingView, speechCloneRows map[string]routing.CapabilityRow, hasVoices map[string]bool, idx runtimeSpecIndex) map[string]bool {
	return foldMappingFlags(views, func(view mappingView) bool {
		clone := speechCloneRows[view.mapping.ID].Verdict == routing.CapabilityYes && viewServesAudio(view, idx)
		return !clone || hasVoices[view.mapping.ID]
	})
}

// verdictYesFlagsByName is the fold for a capability that has no endpoint behind
// it: per gateway model name among views, true only when EVERY one of its
// mappings has a yes verdict in rows (keyed by mapping id). It backs the
// listing's ModelDTO.Embedding and ModelDTO.Rerank. It is the image fold
// (imageFlagsByName) minus the flavor half: embedding and rerank are served
// through no gateway flavor, so there is nothing for viewServesImages /
// viewServesAudio's counterpart to check, and the runtime-spec index is not
// read. Fail-closed exactly as the others are: a "no" row and a MISSING row
// (never probed) both AND in as false, and a name starts true on its first
// mapping and is only ever ANDed down, never up.
func verdictYesFlagsByName(views []mappingView, rows map[string]routing.CapabilityRow) map[string]bool {
	return foldMappingFlags(views, func(view mappingView) bool {
		return rows[view.mapping.ID].Verdict == routing.CapabilityYes
	})
}

// roleByName is THE role fold: per gateway model name among views, the
// routing.ModelRole of the name, backing ModelDTO.Role. Each mapping's role is
// routing.DeriveRole over its runtime type (viewRuntimeType) and its yes
// verdicts (capsByMapping, keyed by mapping id, from the listing's one batch
// read; a nil map -- a failed read -- leaves the type alone to decide). A name
// takes the BEST-ranked role among its mappings (routing.RoleRank), whatever
// their order: the role is established by evidence, so a mapping with no
// verdict and no recognised type (role "other") never overrules a sibling that
// shows what the model is. A name with no mapping is simply absent.
func roleByName(views []mappingView, capsByMapping map[string][]routing.CapabilityRow, idx runtimeSpecIndex) map[string]routing.ModelRole {
	out := make(map[string]routing.ModelRole)
	for _, view := range views {
		name := view.mapping.GatewayModelName
		role := routing.DeriveRole(viewRuntimeType(view, idx), routing.YesCapabilities(capsByMapping[view.mapping.ID]))
		if best, seen := out[name]; !seen || routing.RoleRank(role) < routing.RoleRank(best) {
			out[name] = role
		}
	}
	return out
}

// reasoningByName is THE reasoning fold: per gateway model name among views,
// the levels every covered mapping offers (routing.IntersectReasoning over the
// settings sorted by mapping id). Only mappings whose effective kind
// (routing.EffectiveMappingKind, the kind the probe and the mapping API decide
// by) reads chat_template_kwargs (routing.KindUsesChatTemplateKwargs) take part; a
// covered mapping without a row has its kind's built-in setting
// (routing.BuiltinReasoningForKind: Strata's levels) and otherwise counts as
// empty, which empties the name (fail-closed); uncovered mappings are skipped.
// rowsRead is false when the batch read failed: then no mapping has a row and
// none gets a built-in setting either, since a manual "kein Reasoning" row may
// be on file. A name with no covered mapping, or an empty intersection, is
// absent.
func reasoningByName(views []mappingView, rows map[string]routing.ReasoningSetting, rowsRead bool, idx runtimeSpecIndex) map[string]routing.ReasoningSetting {
	type entry struct {
		id      string
		setting routing.ReasoningSetting
	}
	byName := make(map[string][]entry)
	for _, view := range views {
		kind := routing.EffectiveMappingKind(view.app, idx.specs[view.mapping.ID])
		if !routing.KindUsesChatTemplateKwargs(kind) {
			continue
		}
		setting, ok := rows[view.mapping.ID]
		if !ok && rowsRead {
			setting, _ = routing.BuiltinReasoningForKind(kind)
		}
		name := view.mapping.GatewayModelName
		byName[name] = append(byName[name], entry{id: view.mapping.ID, setting: setting})
	}
	out := make(map[string]routing.ReasoningSetting, len(byName))
	for name, entries := range byName {
		sort.Slice(entries, func(i, j int) bool { return entries[i].id < entries[j].id })
		settings := make([]routing.ReasoningSetting, len(entries))
		for i, e := range entries {
			settings[i] = e.setting
		}
		if rs, ok := routing.IntersectReasoning(settings); ok {
			out[name] = rs
		}
	}
	return out
}

// groupReasoningByName is reasoningByName's group half: each group's reasoning
// is the intersection of its offerable members' results, taken in the group's
// own priority order (OrderedOfferableMembers), so the default follows the
// highest-priority member. A member without reasoning empties the group
// (fail-closed), as does a group with no offerable member.
func groupReasoningByName(entries []groupOverlayEntry, reasoning map[string]routing.ReasoningSetting) map[string]routing.ReasoningSetting {
	out := make(map[string]routing.ReasoningSetting, len(entries))
	for _, e := range entries {
		members := e.OrderedOfferableMembers
		settings := make([]routing.ReasoningSetting, 0, len(members))
		complete := len(members) > 0
		for _, m := range members {
			rs, ok := reasoning[m]
			if !ok {
				complete = false
				break
			}
			settings = append(settings, rs)
		}
		if !complete {
			continue
		}
		if rs, ok := routing.IntersectReasoning(settings); ok {
			out[e.Name] = rs
		}
	}
	return out
}

// groupRoleByName is roleByName's group half: each group's role is the
// best-ranked role among its offerable members (roles keyed by member name), and
// "other" for a group with no offerable member, or none whose role is known.
func groupRoleByName(entries []groupOverlayEntry, roles map[string]routing.ModelRole) map[string]routing.ModelRole {
	out := make(map[string]routing.ModelRole, len(entries))
	for _, e := range entries {
		best := routing.RoleOther
		for _, member := range e.OrderedOfferableMembers {
			if role, ok := roles[member]; ok && routing.RoleRank(role) < routing.RoleRank(best) {
				best = role
			}
		}
		out[e.Name] = best
	}
	return out
}

// roleOrOther is a role, or routing.RoleOther for the empty one: a name no
// mapping offers (a vendor-only model, whose row the assembly renders with zero
// listing data) has no entry in the role fold, and ModelDTO.Role is never empty.
func roleOrOther(role routing.ModelRole) routing.ModelRole {
	if role == "" {
		return routing.RoleOther
	}
	return role
}

// viewRuntimeType is the runtime server kind a mapping is served by, the type
// half of its role: the EFFECTIVE type of its runtime spec when it has one (the
// explicit spec type, else the one detected from the binary -- the same value the
// agent is pushed), else the kind its application declares when that is one of the
// kinds the type vocabulary names, else "" (no type signal). The application
// fallback exists for mappings no agent manages, which have no spec: a plain vLLM
// application is a chat server whether or not an agent launched it. A proxy
// application (litellm, llama_swap) and a server_agent application with no spec
// row host anything and so say nothing.
func viewRuntimeType(view mappingView, idx runtimeSpecIndex) routing.RuntimeSpecType {
	if spec, ok := idx.specs[view.mapping.ID]; ok {
		return routing.EffectiveRuntimeSpecType(spec)
	}
	switch view.app.Type {
	case routing.ProviderVLLM:
		return routing.RuntimeSpecTypeVLLM
	case routing.ProviderLlamaCPP:
		return routing.RuntimeSpecTypeLlamaCpp
	case routing.ProviderOllama:
		return routing.RuntimeSpecTypeOllama
	case routing.ProviderStableDiffusionCpp:
		return routing.RuntimeSpecTypeStableDiffusionCpp
	case routing.ProviderAudioCpp:
		return routing.RuntimeSpecTypeAudioCpp
	case routing.ProviderVllmSR:
		return routing.RuntimeSpecTypeVllmSR
	case routing.ProviderStrata:
		return routing.RuntimeSpecTypeStrata
	}
	return ""
}

// foldMappingFlags is the per-name AND shared by the capability folds: for each
// gateway model name among views, true only when ok holds for EVERY one of its
// mappings. A name starts true on its first mapping and is only ever ANDed
// down, never up, so the fold is fail-closed and a name with no mapping is
// simply absent.
func foldMappingFlags(views []mappingView, ok func(mappingView) bool) map[string]bool {
	out := make(map[string]bool)
	for _, view := range views {
		name := view.mapping.GatewayModelName
		acc, seen := out[name]
		if !seen {
			acc = true
		}
		out[name] = acc && ok(view)
	}
	return out
}

// groupCapabilityFlags is the group half of a per-name capability fold: each
// group's flag is the AND of its offerable members' flags, and false
// (fail-closed) for a group with no offerable member.
func groupCapabilityFlags(entries []groupOverlayEntry, flags map[string]bool) map[string]bool {
	out := make(map[string]bool, len(entries))
	for _, e := range entries {
		all := len(e.OrderedOfferableMembers) > 0
		for _, member := range e.OrderedOfferableMembers {
			if !flags[member] {
				all = false
				break
			}
		}
		out[e.Name] = all
	}
	return out
}

// groupCapabilityFlagsOr is groupCapabilityFlags' OR twin, for the speech_clone
// axis: a group is a clone group when ANY offerable member is one, the inverse of
// the fail-closed AND the serve-folds use, and false for a group with no offerable
// member. See speechCloneFlagsByName for why this axis ORs where the others AND
// (it HIDES rather than serves, so hiding a group because one member is a clone
// model is the safe direction).
func groupCapabilityFlagsOr(entries []groupOverlayEntry, flags map[string]bool) map[string]bool {
	out := make(map[string]bool, len(entries))
	for _, e := range entries {
		anyMember := false
		for _, member := range e.OrderedOfferableMembers {
			if flags[member] {
				anyMember = true
				break
			}
		}
		out[e.Name] = anyMember
	}
	return out
}

// viewServesImages reports whether an image request resolved to this mapping
// would pass both flavor stages, so that the listing's Image never offers a
// model the images endpoint refuses. That is the openai_images flavor half
// (routing.MappingHasAPIFlavor): CANDIDACY admits only an application that
// declares openai_images, and the images relay then holds the mapping's
// effective flavors to it too -- the spec's for a server_agent mapping with a
// spec row, the application's otherwise, exactly as routing.Resolver.targetFrom
// resolves them.
//
// An application whose spec read failed serves no images here (fail-closed):
// its spec may exclude openai_images, and an image flag that is wrong sends an
// image request to a model that refuses it.
func viewServesImages(view mappingView, idx runtimeSpecIndex) bool {
	return viewHasAPIFlavorFailClosed(view, idx, routing.APIFlavorOpenAIImages)
}

// viewServesAudio is viewServesImages' speech twin: whether a speech or a
// transcription request (both are the openai_audio flavor) resolved to this
// mapping would pass both flavor stages. That is the
// openai_audio flavor half (routing.MappingHasAPIFlavor): CANDIDACY admits only
// an application that declares openai_audio, and the speech relay then holds the
// mapping's effective flavors to it too -- the spec's for a server_agent mapping
// with a spec row, the application's otherwise. The same fail-closed answer for
// an application whose spec read failed: its spec may exclude openai_audio, and
// a speech or transcription flag that is wrong sends a request to a model that
// refuses it.
func viewServesAudio(view mappingView, idx runtimeSpecIndex) bool {
	return viewHasAPIFlavorFailClosed(view, idx, routing.APIFlavorOpenAIAudio)
}

// viewHasAPIFlavorFailClosed is the flavor half shared by viewServesImages and
// viewServesAudio: the mapping passes routing.MappingHasAPIFlavor for flavor
// under its effective flavors, and an application whose spec read failed
// (idx.failed) passes nothing, since the unreadable spec may be the very thing
// that excludes the flavor.
func viewHasAPIFlavorFailClosed(view mappingView, idx runtimeSpecIndex, flavor string) bool {
	if _, failed := idx.failed[view.app.ID]; failed {
		return false
	}
	return routing.MappingHasAPIFlavor(view.app, idx.effective(view), flavor)
}

// runtimeSpecIndex is the runtime-spec state every portal flavor fold reads
// for a set of mapping views: the spec row of each server_agent mapping that
// has one, keyed by mapping id, and the server_agent applications whose spec
// read failed, keyed by application id. The zero value is an index with no
// spec and no failure. Build it with runtimeSpecIndexForViews.
type runtimeSpecIndex struct {
	specs  map[string]routing.RuntimeSpec
	failed map[string]struct{}
}

// runtimeSpecIndexForViews reads the runtime specs of every server_agent
// application among views into one runtimeSpecIndex. It costs one
// RuntimeSpecsByApplication read per distinct server_agent application -- at
// most one per server -- and none for views without one. An application whose
// read fails lands in failed rather than being guessed at, and is logged: an
// unlogged degrade would look like a normal listing.
func (s *Service) runtimeSpecIndexForViews(ctx context.Context, views []mappingView) runtimeSpecIndex {
	idx := runtimeSpecIndex{specs: make(map[string]routing.RuntimeSpec), failed: make(map[string]struct{})}
	seen := make(map[string]struct{})
	for _, view := range views {
		if view.app.Type != routing.ProviderServerAgent {
			continue
		}
		if _, done := seen[view.app.ID]; done {
			continue
		}
		seen[view.app.ID] = struct{}{}
		specs, err := s.routes.RuntimeSpecsByApplication(ctx, view.app.ID)
		if err != nil {
			slog.Warn("portal: runtime spec read failed; the application's models are listed under its own flavors and modes, and image is withheld for them",
				"app_id", view.app.ID, "err", err)
			idx.failed[view.app.ID] = struct{}{}
			continue
		}
		for _, spec := range specs {
			idx.specs[spec.MappingID] = spec
		}
	}
	return idx
}

// effective returns view's effective flavors and modes
// (routing.EffectiveFields): its spec row's for a server_agent mapping that
// has one, the application's otherwise. An application whose spec read failed
// has no spec row in the index, so its mappings get the application's own
// fields, the fail-open direction; viewServesImages, which fails closed,
// checks failed before it asks.
func (idx runtimeSpecIndex) effective(view mappingView) routing.EffectiveSpecFields {
	spec, hasSpec := idx.specs[view.mapping.ID]
	return routing.EffectiveFields(view.app, spec, hasSpec)
}

// kind returns view's effective upstream kind: the effective runtime spec type
// (routing.EffectiveRuntimeSpecType) of a server_agent mapping that has a spec
// row in the index, the application type otherwise -- the same kind
// effectiveFlavorMarkers reports as DecisionsKind.
func (idx runtimeSpecIndex) kind(view mappingView) string {
	if view.app.Type == routing.ProviderServerAgent {
		if spec, ok := idx.specs[view.mapping.ID]; ok {
			return string(routing.EffectiveRuntimeSpecType(spec))
		}
	}
	return view.app.Type
}

func (s *Service) dashboardRouteData(ctx context.Context, token auth.Token) (string, []RouteDTO) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return "0/0", []RouteDTO{}
	}
	servers = aiRoleServers(servers)
	healthy := 0
	for _, server := range servers {
		if server.Status == routing.ServerStatusActive && server.HealthStatus == routing.HealthHealthy {
			healthy++
		}
	}
	metric := strconv.Itoa(healthy) + "/" + strconv.Itoa(len(servers))
	// visibleMappingViews (not the token-less activeMappingViews) so a
	// non-provisioned principal's "Live Model Routes" table never surfaces a
	// {model, host} pair on a server they may not use (Resource Groups Phase 2
	// — Fix round 1; GET /api/portal/dashboard is reachable to ANY gateway:use
	// token, not admin-gated, so this table was the one remaining leak of what
	// Models()/ModelServers() already hide). The healthy/total server COUNT
	// above is left unscoped — it names no model or host, only an aggregate
	// fleet-wide tally.
	views, err := s.visibleMappingViews(ctx, token)
	if err != nil {
		return metric, []RouteDTO{}
	}
	// Hidden/locked suppression (security fix — closes the gap the
	// VISIBILITY-SURFACE MATRIX below used to flag as a TODO): a non-admin
	// must not see a hidden/locked model's route here either, mirroring
	// modelsResponse(suppress=true)'s drop from Models(). Computed once per
	// call, and only for a non-admin — an admin (isAdmin) sees every route
	// unfiltered, same as ManageModels(). For an admin visByLower stays nil, so
	// the nil-map lookup below returns "" and isHiddenOrLocked never suppresses.
	// For a non-admin it fails CLOSED on a ModelSettings store error: rather
	// than fall back to no suppression and leak hidden/locked routes during a
	// blip, drop all routes (same empty-on-error shape this function already
	// returns for a visibleMappingViews failure just above, and consistent with
	// modelGroupOverlay, which propagates the identical error out of Models()).
	var visByLower map[string]string
	if !isAdmin(token) {
		var visErr error
		visByLower, visErr = s.modelVisibilityByLower(ctx)
		if visErr != nil {
			return metric, []RouteDTO{}
		}
	}
	out := make([]RouteDTO, 0, len(views))
	for _, view := range views {
		if isHiddenOrLocked(visByLower[strings.ToLower(strings.TrimSpace(view.mapping.GatewayModelName))]) {
			continue
		}
		out = append(out, RouteDTO{
			ID:       view.mapping.ID,
			Model:    view.mapping.GatewayModelName,
			Provider: view.app.Type,
			Host:     view.server.Name,
			Status:   routing.ServerStatusActive,
		})
	}
	// The principal's vendor-account models (ChatGPT/OpenAI/Anthropic accounts, its
	// own and the ones shared with it) are part of what they can route to, so the
	// table lists them next to the self-hosted routes -- the dashboard half of the
	// vendor overlay the model listings already carry (vendorDashboardRoutes).
	out = append(out, s.vendorDashboardRoutes(ctx, token)...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Model == out[j].Model {
			return out[i].ID < out[j].ID
		}
		return out[i].Model < out[j].Model
	})
	return metric, out
}

// ListServers returns every server the principal may manage: system-scope
// sees ALL (unconditional bypass); anyone else sees the union of
// ServersByAdminGroups(serverManageGroupIDs) and ServersByOwner(principal),
// deduped by server id (first occurrence wins: group-linked before owned).
// An ungrouped legacy server (no server_admin_groups row) surfaces for a
// non-system caller ONLY via ServerOwners -- Phase B, spec 2026-08-10.
func (s *Service) ListServers(ctx context.Context, principal auth.Token) (ServerListResponse, error) {
	var servers []routing.AIServer
	if isSystem(principal) {
		all, err := s.routes.AIServers(ctx)
		if err != nil {
			return ServerListResponse{}, err
		}
		servers = all
	} else {
		manageGroups, err := s.serverManageGroupIDs(ctx, principal)
		if err != nil {
			return ServerListResponse{}, err
		}
		groupIDs := make([]string, 0, len(manageGroups))
		for gid := range manageGroups {
			groupIDs = append(groupIDs, gid)
		}
		var byGroup []routing.AIServer
		if len(groupIDs) > 0 {
			byGroup, err = s.routes.ServersByAdminGroups(ctx, groupIDs)
			if err != nil {
				return ServerListResponse{}, err
			}
		}
		byOwner, err := s.routes.ServersByOwner(ctx, principal.UserID)
		if err != nil {
			return ServerListResponse{}, err
		}
		seen := make(map[string]bool, len(byGroup)+len(byOwner))
		servers = make([]routing.AIServer, 0, len(byGroup)+len(byOwner))
		for _, list := range [][]routing.AIServer{byGroup, byOwner} {
			for _, srv := range list {
				if seen[srv.ID] {
					continue
				}
				seen[srv.ID] = true
				servers = append(servers, srv)
			}
		}
	}
	// ONE settings read for the whole list -- see serverDTO's doc for why this is
	// a consistency property and not a micro-optimisation.
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	out := make([]ServerDTO, 0, len(servers))
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleAI) {
			continue
		}
		dto, err := s.serverDTOWith(ctx, principal, srv, values, settingsOK)
		if err != nil {
			return ServerListResponse{}, err
		}
		out = append(out, dto)
	}
	return ServerListResponse{Data: out}, nil
}

// CreateServer creates an AI-server. Authorization (Phase B, spec
// 2026-08-10): allowed for a system-scope principal OR one who may manage
// servers through at least one admin group (serverManageGroupIDs); a
// principal with neither gets ErrServerForbidden. Every create -- regardless
// of scope -- must additionally link the server to >=1 existing admin-tier
// group (req.AdminGroupIDs, validated by validateAdminGroupIDs); a rejection
// there happens BEFORE the server row is created, so a rejected create never
// leaves an orphan.
func (s *Service) CreateServer(ctx context.Context, principal auth.Token, req CreateServerRequest) (ServerDTO, error) {
	roles := []string{routing.ServerRoleAI}
	if len(req.Roles) > 0 {
		var err error
		if roles, err = routing.NormalizeServerRoles(req.Roles); err != nil {
			return ServerDTO{}, err
		}
	}
	if !isSystem(principal) {
		// Each requested role needs its own right somewhere; the groups the
		// server may be linked into are narrowed to the intersection later.
		for _, role := range roles {
			manageGroups, err := s.manageGroupsForRoles(ctx, principal, []string{role})
			if err != nil {
				return ServerDTO{}, err
			}
			if len(manageGroups) == 0 {
				return ServerDTO{}, ErrServerForbidden
			}
		}
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return ServerDTO{}, ErrServerNameRequired
	}
	// NetBird is honored only when the module is enabled + configured; otherwise
	// the flag is forced false (defensive). A NetBird server's domain is
	// auto-managed by the peer-sync loop, so the required-domain check is skipped
	// only when NetBird will actually manage it.
	netbirdCfg, netbirdOK, _ := s.NetbirdConfig(ctx)
	netbirdEnabled := req.NetbirdEnabled && netbirdOK
	// NetBird-only transport: a normal admin cannot create an off-mesh server (it would be
	// unreachable via the netbird_only outbound refusal). Force the flag on. A system-admin
	// (the "system" scope) may deliberately override, so it is exempt.
	if netbirdOK && !isSystem(principal) && s.NetbirdOnly(ctx) {
		netbirdEnabled = true
	}
	// NetBird policy override + enforcement. A non-system-admin can never opt a
	// server OUT of management, and under deny-by-default + "selected" scope a
	// non-included server has no access policy → force opt-in. System-admins exempt.
	policyOverride := normalizeNetbirdPolicyOverride(req.NetbirdPolicyOverride)
	if netbirdEnabled && !isSystem(principal) {
		pc := s.NetbirdPolicyContext(ctx)
		if pc.ManagePolicies {
			if policyOverride == "exclude" {
				policyOverride = ""
			}
			if pc.EffectivePolicyScope == "selected" && pc.DenyByDefault {
				policyOverride = "include"
			}
		}
	}
	domain := strings.TrimSpace(req.Domain)
	if domain == "" && !netbirdEnabled {
		return ServerDTO{}, ErrServerDomainRequired
	}
	status, err := normalizeServerStatus(req.Status)
	if err != nil {
		return ServerDTO{}, err
	}
	ownerIDs, err := s.validateOwnerIDs(ctx, req.OwnerIDs)
	if err != nil {
		return ServerDTO{}, err
	}
	serverPath, err := checkPathSuffix(req.ServerPathSuffix)
	if err != nil {
		return ServerDTO{}, err
	}
	// Admin-group linkage (Phase B, spec 2026-08-10): validated LAST among the
	// request-shape checks, still strictly BEFORE the server row is created --
	// see the function doc.
	adminGroupIDs, systemGroupID, err := s.validateAdminGroupIDs(ctx, principal, req.AdminGroupIDs, req.SystemGroupID, roles)
	if err != nil {
		return ServerDTO{}, err
	}
	agentPresenceTimeout := 0
	if req.AgentPresenceTimeoutSeconds != nil {
		if *req.AgentPresenceTimeoutSeconds < 0 {
			return ServerDTO{}, ErrServerAgentPresenceTimeoutInvalid
		}
		agentPresenceTimeout = *req.AgentPresenceTimeoutSeconds
	}
	runtimeMaxProcesses := 0
	if req.RuntimeMaxProcesses != nil {
		if *req.RuntimeMaxProcesses < 0 {
			return ServerDTO{}, ErrServerRuntimeLimitInvalid
		}
		runtimeMaxProcesses = *req.RuntimeMaxProcesses
	}
	managedRuntimeOnly := false
	if req.ManagedRuntimeOnly != nil {
		managedRuntimeOnly = *req.ManagedRuntimeOnly
	}
	var estimatedWatts, idleWatts, pricePerKwh, pue float64
	if req.EstimatedWatts != nil {
		if *req.EstimatedWatts < 0 {
			return ServerDTO{}, ErrServerEnergyConfigInvalid
		}
		estimatedWatts = *req.EstimatedWatts
	}
	if req.IdleWatts != nil {
		if *req.IdleWatts < 0 {
			return ServerDTO{}, ErrServerEnergyConfigInvalid
		}
		idleWatts = *req.IdleWatts
	}
	if req.PricePerKwh != nil {
		if *req.PricePerKwh < 0 {
			return ServerDTO{}, ErrServerEnergyConfigInvalid
		}
		pricePerKwh = *req.PricePerKwh
	}
	if req.Pue != nil {
		if *req.Pue < 0 {
			return ServerDTO{}, ErrServerEnergyConfigInvalid
		}
		pue = *req.Pue
	}
	priceUnit := ""
	if req.PriceUnit != nil {
		priceUnit = *req.PriceUnit
	}
	priceUnit = NormalizePriceUnit(priceUnit)
	// RPC cluster settings are validated last, after every pre-existing check.
	lanAddress := ""
	if req.LANAddress != nil {
		if lanAddress, err = normalizeLANAddress(*req.LANAddress); err != nil {
			return ServerDTO{}, err
		}
	}
	var headGroups []string
	if req.RPCAllowedHeadGroups != nil {
		if headGroups, err = s.validateRPCHeadGroups(ctx, *req.RPCAllowedHeadGroups); err != nil {
			return ServerDTO{}, err
		}
	}
	now := s.clock().UTC()
	server := routing.AIServer{
		ID: "srv_" + compactRandomHex(16), Name: name, Domain: domain, ServerPathSuffix: serverPath,
		Roles:  roles,
		Status: status, HealthStatus: routing.HealthUnknown, NetbirdEnabled: netbirdEnabled,
		NetbirdPolicyOverride:       policyOverride,
		AgentPresenceTimeoutSeconds: agentPresenceTimeout,
		RuntimeMaxProcesses:         runtimeMaxProcesses,
		ManagedRuntimeOnly:          managedRuntimeOnly,
		EstimatedWatts:              estimatedWatts,
		IdleWatts:                   idleWatts,
		PricePerKwh:                 pricePerKwh,
		Pue:                         pue,
		PriceUnit:                   priceUnit,
		LANAddress:                  lanAddress,
		LANSource:                   lanSourceForNewServer(lanAddress),
		LANBindOnly:                 req.LANBindOnly != nil && *req.LANBindOnly,
		RPCMemberEnabled:            req.RPCMemberEnabled != nil && *req.RPCMemberEnabled,
		RPCAllowedHeadGroups:        encodeRPCHeadGroups(headGroups),
		CreatedAt:                   now, UpdatedAt: now,
	}
	if err := s.routes.CreateAIServer(ctx, server); err != nil {
		return ServerDTO{}, err
	}
	if err := s.routes.SetServerOwners(ctx, server.ID, ownerIDs); err != nil {
		return ServerDTO{}, err
	}
	// Admin-group linkage persist (Phase B, spec 2026-08-10): AFTER the server
	// row exists (server_admin_groups.server_id is an FK), BEFORE returning.
	if err := s.routes.UpdateServerSystemGroup(ctx, server.ID, systemGroupID); err != nil {
		return ServerDTO{}, err
	}
	server.SystemGroupID = systemGroupID
	for _, gid := range adminGroupIDs {
		if err := s.routes.SetServerAdminGroup(ctx, server.ID, gid); err != nil {
			return ServerDTO{}, err
		}
	}
	// Best-effort NetBird setup-key generation. The server ALREADY exists; any
	// failure is surfaced via NetbirdError and NEVER fails the create.
	if netbirdEnabled {
		sk, hookErr := s.generateNetbirdSetupKey(ctx, netbirdCfg, server, "")
		if hookErr != nil {
			dto, dtoErr := s.serverDTO(ctx, principal, server)
			if dtoErr != nil {
				return ServerDTO{}, dtoErr
			}
			dto.NetbirdError = hookErr.Error()
			return dto, nil
		}
		server.NetbirdSetupKeyID = sk.ID
		// Mirror the hook's store writes onto the local struct so the create response
		// DTO reflects them (the setup key marks the peer portal-managed).
		server.NetbirdPeerManaged = true
		dto, dtoErr := s.serverDTO(ctx, principal, server)
		if dtoErr != nil {
			return ServerDTO{}, dtoErr
		}
		dto.NetbirdSetupKey = sk.Key
		dto.NetbirdSetupCommand = netbirdSetupCommand(netbirdCfg.URL, sk.Key)
		return dto, nil
	}
	return s.serverDTO(ctx, principal, server)
}

func (s *Service) GetServer(ctx context.Context, principal auth.Token, id string) (ServerDTO, error) {
	server, err := s.authorizeServerView(ctx, principal, id)
	if err != nil {
		return ServerDTO{}, err
	}
	return s.serverDTO(ctx, principal, server)
}

func (s *Service) UpdateServer(ctx context.Context, principal auth.Token, id string, req UpdateServerRequest) (ServerDTO, error) {
	server, err := s.authorizeServerInfra(ctx, principal, id)
	if err != nil {
		return ServerDTO{}, err
	}
	if req.OwnerIDs != nil && !isAdmin(principal) {
		return ServerDTO{}, ErrServerForbidden
	}
	// Validate everything that can fail BEFORE persisting anything.
	var ownerIDs []string
	if req.OwnerIDs != nil {
		ownerIDs, err = s.validateOwnerIDs(ctx, *req.OwnerIDs)
		if err != nil {
			return ServerDTO{}, err
		}
	}
	nameChanged := false
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			return ServerDTO{}, ErrServerNameRequired
		}
		nameChanged = name != server.Name
		server.Name = name
	}
	if req.Domain != nil {
		domain := strings.TrimSpace(*req.Domain)
		if domain == "" {
			return ServerDTO{}, ErrServerDomainRequired
		}
		server.Domain = domain
	}
	if req.ServerPathSuffix != nil {
		v, err := checkPathSuffix(*req.ServerPathSuffix)
		if err != nil {
			return ServerDTO{}, err
		}
		server.ServerPathSuffix = v
	}
	if req.Status != nil {
		status, err := normalizeServerStatus(*req.Status)
		if err != nil {
			return ServerDTO{}, err
		}
		server.Status = status
	}
	if req.NetbirdEnabled != nil {
		// Turning the flag ON is honored only when the module is enabled +
		// configured; turning it OFF is always allowed. UpdateServer never
		// generates a setup key (that is create/regenerate only).
		server.NetbirdEnabled = *req.NetbirdEnabled && s.NetbirdModuleEnabled(ctx)
		// The peer sync skips non-NetBird servers, so a stale mesh address
		// would never be refreshed: drop it whenever the flag ends up off.
		if !server.NetbirdEnabled {
			server.NetbirdIP = ""
		}
	}
	if req.AgentPresenceTimeoutSeconds != nil {
		if *req.AgentPresenceTimeoutSeconds < 0 {
			return ServerDTO{}, ErrServerAgentPresenceTimeoutInvalid
		}
		server.AgentPresenceTimeoutSeconds = *req.AgentPresenceTimeoutSeconds
	}
	if req.RuntimeMaxProcesses != nil {
		if *req.RuntimeMaxProcesses < 0 {
			return ServerDTO{}, ErrServerRuntimeLimitInvalid
		}
		server.RuntimeMaxProcesses = *req.RuntimeMaxProcesses
	}
	if req.ManagedRuntimeOnly != nil {
		server.ManagedRuntimeOnly = *req.ManagedRuntimeOnly
	}
	if req.EstimatedWatts != nil {
		if *req.EstimatedWatts < 0 {
			return ServerDTO{}, ErrServerEnergyConfigInvalid
		}
		server.EstimatedWatts = *req.EstimatedWatts
	}
	if req.IdleWatts != nil {
		if *req.IdleWatts < 0 {
			return ServerDTO{}, ErrServerEnergyConfigInvalid
		}
		server.IdleWatts = *req.IdleWatts
	}
	if req.PricePerKwh != nil {
		if *req.PricePerKwh < 0 {
			return ServerDTO{}, ErrServerEnergyConfigInvalid
		}
		server.PricePerKwh = *req.PricePerKwh
	}
	if req.Pue != nil {
		if *req.Pue < 0 {
			return ServerDTO{}, ErrServerEnergyConfigInvalid
		}
		server.Pue = *req.Pue
	}
	if req.PriceUnit != nil {
		server.PriceUnit = NormalizePriceUnit(*req.PriceUnit)
	}
	// RPC cluster settings: validated after every pre-existing check.
	if req.LANAddress != nil {
		v, err := normalizeLANAddress(*req.LANAddress)
		if err != nil {
			return ServerDTO{}, err
		}
		if v != "" && v == server.NetbirdIP {
			// A NetBird address is never a LAN address.
			return ServerDTO{}, ErrServerLANAddressInvalid
		}
		server.LANAddress = v
		switch {
		case req.LANSource != nil:
		case v != "":
			server.LANSource = routing.LANSourceManual
		case configuredLANSource(server) == routing.LANSourceManual:
			server.LANSource = routing.LANSourceAuto
		}
	}
	if req.LANSource != nil {
		src := strings.TrimSpace(*req.LANSource)
		if src != routing.LANSourceAuto && src != routing.LANSourceInterface && src != routing.LANSourceManual {
			return ServerDTO{}, ErrServerLANSourceInvalid
		}
		server.LANSource = src
	}
	if req.LANInterfaceID != nil {
		server.LANInterfaceID = strings.TrimSpace(*req.LANInterfaceID)
	}
	if configuredLANSource(server) == routing.LANSourceInterface && server.LANInterfaceID == "" {
		return ServerDTO{}, ErrServerLANInterfaceRequired
	}
	if req.LANBindOnly != nil {
		server.LANBindOnly = *req.LANBindOnly
	}
	if req.RPCMemberEnabled != nil {
		server.RPCMemberEnabled = *req.RPCMemberEnabled
	}
	if req.RPCAllowedHeadGroups != nil {
		ids, err := s.validateRPCHeadGroups(ctx, *req.RPCAllowedHeadGroups)
		if err != nil {
			return ServerDTO{}, err
		}
		server.RPCAllowedHeadGroups = encodeRPCHeadGroups(ids)
	} else if server.RPCAllowedHeadGroups == "" {
		server.RPCAllowedHeadGroups = "[]"
	}
	// A non-NetBird server must have a domain (mirrors the create-path guard). Only
	// a NetBird-enabled server may have an empty domain (auto-managed by the sync
	// loop); disabling NetBird on an as-yet-unsynced (empty-domain) server without
	// supplying one would otherwise leave a domainless server the sync then ignores.
	if !server.NetbirdEnabled && server.Domain == "" {
		return ServerDTO{}, ErrServerDomainRequired
	}
	server.UpdatedAt = s.clock().UTC()
	if err := s.routes.UpdateAIServer(ctx, server); err != nil {
		return ServerDTO{}, err
	}
	// The full-row write leaves the mesh address to the NetBird state
	// writes, so the one dropped above is cleared on its own.
	if req.NetbirdEnabled != nil && !server.NetbirdEnabled {
		if err := s.routes.ClearServerNetbirdIP(ctx, server.ID); err != nil {
			return ServerDTO{}, err
		}
	}
	// Best-effort, immediately after the successful row write and long before
	// the NetBird round trip below: the AI SERVER row is row 1 of THE RULE's
	// list on notifyRuntimeChanged -- RuntimeMaxProcesses is the document's
	// max_processes -- and UpdateServer is the only path that writes it.
	//
	// UNCONDITIONAL for this server, deliberately, on both counts:
	//
	//   - Not gated on req.RuntimeMaxProcesses != nil. That is precisely the
	//     "relevant fields" allow-list THE RULE rejects: a second, uncompiled
	//     copy of AgentRuntimeConfig's derivation that rots the day the
	//     document reads a second server column.
	//   - Not gated on the server actually HAVING a server_agent application
	//     either, even though most servers do not. Such a gate would need an
	//     ApplicationsByServer read on every server edit, it would be a second
	//     copy of AgentRuntimeConfig's own server_agent lookup (the same rot),
	//     and it would be racy against a concurrent application create. It
	//     would also buy nothing: gateway.Server.PushRuntimeConfig already
	//     fail-closes on "no runtime_manager agent connected for this server"
	//     with a map lookup, before it reads any row -- a cheaper and strictly
	//     more accurate version of the same test, at the point of delivery. A
	//     server that does have a connected agent but no server_agent
	//     application pushes the empty document, whose ETag is unchanged, and
	//     the agent's driver no-ops.
	//
	// Placed before the SetServerOwners write below rather than after it: the
	// row change has already landed, and owners are no part of the document, so
	// a failing owner write must not swallow the announcement.
	s.notifyRuntimeChanged(server.ID)
	// The row is also an input of every cluster the server takes part in: its
	// mesh IP, LAN address and bind switch, Domain, NetBird enablement, RPC
	// membership and consent shape the head's endpoints and every member's
	// network settings, and decide whether the cluster is pushed at all. The
	// fan-out runs after the peer rename below, which can move the Domain.
	defer s.NotifyClustersOfServer(ctx, server.ID)
	if req.OwnerIDs != nil {
		if err := s.routes.SetServerOwners(ctx, server.ID, ownerIDs); err != nil {
			return ServerDTO{}, err
		}
	}
	// A NetBird-linked server's name IS its peer's DNS name: on a rename, rename the
	// peer NOW and pull the domain to the peer's new dns_label so both take effect
	// immediately (the periodic sync loop is otherwise up to one interval behind).
	// Best-effort: any NetBird error leaves the stored name saved + the domain as-is;
	// the sync loop reconciles later.
	if nameChanged && server.NetbirdEnabled && server.NetbirdPeerID != "" {
		server.Domain, server.NetbirdConnected = s.reconcileServerPeerName(ctx, server.ID, server.NetbirdPeerID, server.Name, server.Domain, server.NetbirdConnected)
	}
	return s.serverDTO(ctx, principal, server)
}

// SetServerAdminGroups replaces a server's linked admin-group set (Phase B,
// spec 2026-08-10 -- the linkage editor's write path). authorizeServerInfra
// (the right of every role the server carries) gates FIRST (404-no-leak: only a current owner/manager/system principal may see
// or edit the linkage at all), THEN the new set is validated by the SAME
// rules CreateServer uses (validateAdminGroupIDs: each id existing
// ADMIN-tier +, for a non-system caller, in serverManageGroupIDs; every
// chosen group sharing one parent; >=1 required). The delta vs the server's
// CURRENT admin groups is applied (SetServerAdminGroup for additions,
// RemoveServerAdminGroup for removals).
//
// Containment root is IMMUTABLE once set (spec non-goal: "Kein Reparenting
// der System-Gruppe eines Servers ueber verschiedene Tenants"): for an
// ALREADY-grouped server (server.SystemGroupID != "") the new set's derived
// common parent must equal the server's CURRENT root, or the call is
// rejected as ErrServerAdminGroupParentMismatch -- this is checked
// EXPLICITLY below, independent of the caller's scope (NOT via
// validateAdminGroupIDs's systemGroupHint parameter, which only applies its
// cross-check under system-scope -- a plain admin who happens to
// own/co-manage admin groups in two different tenants would otherwise be
// able to swap a grouped server's linked groups for ones under a DIFFERENT
// system group and thereby relocate its containment root; that is exactly
// the scenario this guard closes, for EVERY principal, including system).
// UpdateServerSystemGroup therefore fires ONLY the very first time an
// UNGROUPED legacy server (SystemGroupID=="") gets its first link -- once
// set, the guard above holds it fixed on every later call.
func (s *Service) SetServerAdminGroups(ctx context.Context, principal auth.Token, id string, groupIDs []string) (ServerDTO, error) {
	server, err := s.authorizeServerInfra(ctx, principal, id)
	if err != nil {
		return ServerDTO{}, err
	}
	ids, systemGroupID, err := s.validateAdminGroupIDs(ctx, principal, groupIDs, "", serverRolesOf(server))
	if err != nil {
		return ServerDTO{}, err
	}
	if server.SystemGroupID != "" && systemGroupID != server.SystemGroupID {
		return ServerDTO{}, ErrServerAdminGroupParentMismatch
	}
	// The admin groups are the default consent of a cluster member and the
	// groups a head is admitted by, so every cluster of the server follows
	// them -- also after a partial write.
	defer s.NotifyClustersOfServer(ctx, server.ID)
	current, err := s.routes.ServerAdminGroups(ctx, id)
	if err != nil {
		return ServerDTO{}, err
	}
	currentSet := make(map[string]bool, len(current))
	for _, gid := range current {
		currentSet[gid] = true
	}
	wantSet := make(map[string]bool, len(ids))
	for _, gid := range ids {
		wantSet[gid] = true
	}
	for _, gid := range ids {
		if !currentSet[gid] {
			if err := s.routes.SetServerAdminGroup(ctx, id, gid); err != nil {
				return ServerDTO{}, err
			}
		}
	}
	for _, gid := range current {
		if !wantSet[gid] {
			if err := s.routes.RemoveServerAdminGroup(ctx, id, gid); err != nil {
				return ServerDTO{}, err
			}
		}
	}
	// Reached ONLY on the first grouping of a previously-ungrouped server
	// (server.SystemGroupID=="" here): the immutability guard above already
	// rejected any attempt to move an ALREADY-grouped server's root, so this
	// branch can no longer fire on a later call for the same server.
	if systemGroupID != server.SystemGroupID {
		if err := s.routes.UpdateServerSystemGroup(ctx, id, systemGroupID); err != nil {
			return ServerDTO{}, err
		}
		server.SystemGroupID = systemGroupID
	}
	return s.serverDTO(ctx, principal, server)
}

// ServerAdminGroupCandidates lists the admin-tier groups the caller may
// create/link a server into (drives the create-server / linkage-editor
// picker's auto-select-one / mandatory-choose-many / no-groups-hint logic).
// roles are the roles the server will carry (nil or empty: [ai], the
// pre-storage behaviour; an unknown role is routing.ErrServerRoleUnknown). A
// system-scope principal gets EVERY admin-tier group (may link into any of
// them, per validateAdminGroupIDs); anyone else gets exactly the groups
// manageGroupsForRoles(roles) returns, i.e. those where they hold the right of
// every role (owner or the matching co-manager flag).
func (s *Service) ServerAdminGroupCandidates(ctx context.Context, principal auth.Token, roles []string) ([]AdminGroupCandidateDTO, error) {
	if len(roles) == 0 {
		roles = []string{routing.ServerRoleAI}
	}
	roles, err := routing.NormalizeServerRoles(roles)
	if err != nil {
		return nil, err
	}
	groups, err := s.candidateAdminGroups(ctx, principal, roles)
	if err != nil {
		return nil, err
	}
	out := make([]AdminGroupCandidateDTO, 0, len(groups))
	for _, g := range groups {
		out = append(out, AdminGroupCandidateDTO{
			ID: g.ID, Name: g.Name, ParentGroupID: g.ParentGroupID, ParentGroupName: s.parentGroupName(ctx, g),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// candidateAdminGroups lists the admin-tier groups the principal may link a
// server into: every one for system scope, else those they manage for every
// role in roles (a group that vanished since the enumeration is skipped).
func (s *Service) candidateAdminGroups(ctx context.Context, principal auth.Token, roles []string) ([]store.UserGroup, error) {
	if isSystem(principal) {
		return s.groups.ListUserGroupsByTier(ctx, store.GroupTierAdmin)
	}
	manageGroups, err := s.manageGroupsForRoles(ctx, principal, roles)
	if err != nil {
		return nil, err
	}
	var groups []store.UserGroup
	for gid := range manageGroups {
		g, err := s.groups.UserGroupByID(ctx, gid)
		if err != nil {
			// linked group vanished between the enumeration and this
			// lookup; skip rather than fail the whole candidate list.
			continue
		}
		groups = append(groups, g)
	}
	return groups, nil
}

// parentGroupName is the name of g's parent group ("" when it has none or the
// lookup fails).
func (s *Service) parentGroupName(ctx context.Context, g store.UserGroup) string {
	if g.ParentGroupID == "" {
		return ""
	}
	parent, err := s.groups.UserGroupByID(ctx, g.ParentGroupID)
	if err != nil {
		return ""
	}
	return parent.Name
}

// AdminGroupCandidateDTO is a no-leak reference to an admin-tier group the
// caller may create/link a server into, plus its containment root's id/name
// (the server's future SystemGroupID) -- Phase B, spec 2026-08-10.
type AdminGroupCandidateDTO struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ParentGroupID   string `json:"parent_group_id"`
	ParentGroupName string `json:"parent_group_name"`
}

// reconcileServerPeerName is the synchronous, best-effort NetBird reconcile run when
// a linked server's name changes: it renames the server's peer to match serverName
// (when it differs) and updates the stored domain to the peer's (new) dns_label +
// connected. It returns the (domain, connected) it persisted so the caller can
// refresh its in-memory server for the response DTO; on ANY NetBird error (module
// off, GetPeer/rename/persist failure) it returns the passed-in (domain, connected)
// unchanged — the sync loop is the backstop, and a rename failure never fails the
// edit.
func (s *Service) reconcileServerPeerName(ctx context.Context, id, peerID, serverName, domain string, connected bool) (string, bool) {
	cfg, ok, cErr := s.NetbirdConfig(ctx)
	if !ok || cErr != nil {
		return domain, connected
	}
	ncfg := netbird.Config{URL: cfg.URL, Token: cfg.Token}
	peer, gErr := netbird.GetPeer(ctx, ncfg, netbirdCallTimeout, peerID)
	if gErr != nil {
		slog.Debug("netbird: server-rename reconcile: get peer failed", "server_id", id, "error", gErr)
		return domain, connected
	}
	if peer.Name != serverName {
		if renamed, rErr := netbird.UpdatePeerName(ctx, ncfg, netbirdCallTimeout, peer, serverName); rErr == nil {
			peer = renamed
		} else {
			slog.Debug("netbird: server-rename reconcile: rename failed", "server_id", id, "error", rErr)
		}
	}
	newDomain := domain
	if peer.DNSLabel != "" {
		newDomain = peer.DNSLabel
	}
	if uErr := s.routes.UpdateServerNetbirdState(ctx, id, newDomain, peer.ID, peer.IP, peer.Connected); uErr != nil {
		slog.Debug("netbird: server-rename reconcile: persist state failed", "server_id", id, "error", uErr)
		return domain, connected
	}
	return newDomain, peer.Connected
}

// DeleteServer removes an AI-server row. It always best-effort deletes the
// per-server tracking group ("op-gw-<id>") from NetBird first (unchanged). When
// deletePeer is set AND the module is configured, it additionally deletes the
// NetBird PEER + SETUP KEY (opt-in, from the delete-server checkbox). Every
// NetBird call is best-effort + timeout-bounded: a failure is reported via the
// returned netbirdCleanupFailed flag but NEVER fails the row delete.
func (s *Service) DeleteServer(ctx context.Context, principal auth.Token, id string, deletePeer bool) (bool, error) {
	server, err := s.authorizeServerInfra(ctx, principal, id)
	if err != nil {
		return false, err
	}
	// A cluster member is refused like its manual member spec: the delete
	// would take the membership row with it, and the head would then run on
	// fewer members than its operator configured. Remove the member from the
	// head first.
	if err := s.clusterMemberServerInUse(ctx, principal, server.ID); err != nil {
		return false, err
	}
	// The server's own cluster heads go with it, and with them the members
	// derived into their member servers' documents.
	clusterServers := s.clusterServersOfServer(ctx, server.ID)
	// Best-effort: delete the per-server tracking group ("op-gw-<id>") from NetBird
	// before removing the row. A NetBird error must NOT fail the delete (log + drop).
	if server.NetbirdGroupID != "" {
		if cfg, ok, cErr := s.NetbirdConfig(ctx); ok && cErr == nil {
			ncfg := netbird.Config{URL: cfg.URL, Token: cfg.Token}
			if dErr := netbird.DeleteGroup(ctx, ncfg, netbirdCallTimeout, server.NetbirdGroupID); dErr != nil {
				slog.Debug("netbird: delete tracking group on server delete failed", "server_id", server.ID, "group_id", server.NetbirdGroupID, "error", dErr)
			}
			// Best-effort: also delete the server's access policy ("op-gw-access-<id>").
			// A NetBird error is logged inside deleteServerPolicy and never fails the delete.
			s.deleteServerPolicy(ctx, ncfg, server.ID)
		}
	}
	// Opt-in peer + setup-key cleanup (best-effort, module permitting). A failure of
	// either is recorded in netbirdCleanupFailed but never aborts the row delete.
	netbirdCleanupFailed := false
	if deletePeer {
		if cfg, ok, cErr := s.NetbirdConfig(ctx); ok && cErr == nil {
			ncfg := netbird.Config{URL: cfg.URL, Token: cfg.Token}
			if server.NetbirdPeerID != "" {
				if dErr := netbird.DeletePeer(ctx, ncfg, netbirdCallTimeout, server.NetbirdPeerID); dErr != nil {
					netbirdCleanupFailed = true
					slog.Debug("netbird: delete peer on server delete failed", "server_id", server.ID, "peer_id", server.NetbirdPeerID, "error", dErr)
				}
			}
			if server.NetbirdSetupKeyID != "" {
				if dErr := netbird.DeleteSetupKey(ctx, ncfg, netbirdCallTimeout, server.NetbirdSetupKeyID); dErr != nil {
					netbirdCleanupFailed = true
					slog.Debug("netbird: delete setup key on server delete failed", "server_id", server.ID, "setup_key_id", server.NetbirdSetupKeyID, "error", dErr)
				}
			}
		}
	}
	// The servers routing to its mirror, and those whose key grants name its
	// keys, are read before its mirror settings go with the row (ruling
	// R-T13d).
	mirrorDependents := s.mirrorDeleteDependents(ctx, server.ID)
	if err := s.routes.DeleteAIServer(ctx, server.ID); err != nil {
		return false, err
	}
	// Its prefill work ends at once (a run it resolved, the fills it was to
	// take), and the documents routing to it drop its endpoint. Deletion is
	// not refused, as with copies.
	s.reconcileMirrorPrefill(ctx)
	s.reconcileMirrorPoliciesAsync()
	for _, sid := range mirrorDependents {
		s.transferDocumentChanged(sid)
	}
	for _, sid := range clusterServers {
		if sid != server.ID {
			s.notifyRuntimeChanged(sid)
		}
	}
	// The server's own policy as a member goes with its row; its heads' grants
	// to other members go with the heads. A server in no cluster has no grant
	// to remove, and its delete never waits on that pass.
	if len(clusterServers) > 0 {
		s.reconcileRPCPolicies(ctx)
	}
	return netbirdCleanupFailed, nil
}

// netbirdCallTimeout bounds every NetBird admin-API call from the portal
// (create hook + regenerate + test). NetBird calls must never use
// http.DefaultClient (no timeout) or block a request indefinitely.
const netbirdCallTimeout = 15 * time.Second

// SetServerEnergyConfig writes ONLY the five per-server energy-config columns
// (estimated_watts, idle_watts, price_per_kwh, pue, price_unit) — the backing
// call for the dedicated Save button on the server edit form's "Energy & cost"
// section. Gated via authorizeServerInfra (an unknown/unauthorized id
// returns ErrServerNotFound → 404 no-leak). Each numeric value must be >= 0
// (else ErrServerEnergyConfigInvalid → 400); priceUnit is normalized via
// NormalizePriceUnit (unknown/empty → the default). A full-replace of the five
// columns (the section always edits them together), so it never clobbers a
// sibling column.
func (s *Service) SetServerEnergyConfig(ctx context.Context, principal auth.Token, id string, estimatedWatts, idleWatts, pricePerKwh, pue float64, priceUnit string) (ServerDTO, error) {
	if _, err := s.authorizeServerInfra(ctx, principal, id); err != nil {
		return ServerDTO{}, err
	}
	if estimatedWatts < 0 || idleWatts < 0 || pricePerKwh < 0 || pue < 0 {
		return ServerDTO{}, ErrServerEnergyConfigInvalid
	}
	if err := s.routes.UpdateServerEnergyConfig(ctx, id, estimatedWatts, idleWatts, pricePerKwh, pue, NormalizePriceUnit(priceUnit)); err != nil {
		return ServerDTO{}, err
	}
	server, err := s.routes.AIServerByID(ctx, id)
	if err != nil {
		return ServerDTO{}, err
	}
	return s.serverDTO(ctx, principal, server)
}

// authorizeServer is the AI-side gate. It loads the server and returns
// ErrServerNotFound unless the server carries the ai role AND the principal
// holds the AI side of it: system scope, an owner (ServerOwners; unchanged,
// orthogonal to group membership), or a can_manage_servers owner/co-manager of
// one of the server's linked admin groups (serverManageGroupIDs) -- Phase B,
// spec 2026-08-10. A storage-only server is therefore invisible here, whoever
// asks, and can_manage_storage_servers never opens this gate. A plain admin
// (no "system" scope) who is neither an owner nor a can_manage_servers
// manager of a linked group gets the same ErrServerNotFound (404-no-leak) as
// a non-member. This is the choke-point of every AI-side server sub-feature
// (ping/energy-adjacent reads, applications and mappings via
// authorizeApplication/authorizeMapping); the storage side uses
// authorizeStorageServer, read-only server surfaces authorizeServerView and
// server infrastructure authorizeServerInfra (see service_server_access.go).
func (s *Service) authorizeServer(ctx context.Context, principal auth.Token, id string) (routing.AIServer, error) {
	server, access, err := s.loadServerAccess(ctx, principal, id)
	if err != nil {
		return routing.AIServer{}, err
	}
	if !server.HasRole(routing.ServerRoleAI) || !access.AI {
		return routing.AIServer{}, ErrServerNotFound
	}
	return server, nil
}

// serverPerfHistoryCap bounds how many telemetry samples a single history read
// returns; the store decimates the window down to this many evenly-spaced points.
const serverPerfHistoryCap = 2000

// ServerPerfHistory returns the persisted telemetry samples for a server over
// the window, gated via authorizeServerView (no existence leak). The
// store decimates to serverPerfHistoryCap; the handler decimates no further.
func (s *Service) ServerPerfHistory(ctx context.Context, principal auth.Token, serverID string, window time.Duration) ([]routing.TelemetrySample, error) {
	if _, err := s.authorizeServerView(ctx, principal, serverID); err != nil {
		return nil, err
	}
	if window <= 0 {
		window = 15 * time.Minute
	}
	to := s.clock().UTC()
	from := to.Add(-window)
	return s.routes.TelemetrySamples(ctx, serverID, from, to, serverPerfHistoryCap)
}

// serverAvailabilityHistoryCap bounds the reduced availability samples a single
// read returns (pathological flapping only; a steady 30d/5min server is ~2 rows).
const serverAvailabilityHistoryCap = 20000

// ServerAvailability returns a server's availability history over the window,
// gated via authorizeServerView (no existence leak). The store applies a
// transition-preserving reduction, so the result is small.
func (s *Service) ServerAvailability(ctx context.Context, principal auth.Token, serverID string, window time.Duration) ([]routing.ServerAvailabilitySample, error) {
	if _, err := s.authorizeServerView(ctx, principal, serverID); err != nil {
		return nil, err
	}
	if window <= 0 {
		window = time.Hour
	}
	to := s.clock().UTC()
	from := to.Add(-window)
	return s.routes.ServerAvailabilitySamples(ctx, serverID, from, to, serverAvailabilityHistoryCap)
}

// ServerHardware returns a server's latest static hardware inventory, gated
// via authorizeServerView (either side of the server; no existence leak). found==false means
// no ServerAgent has reported hardware yet.
func (s *Service) ServerHardware(ctx context.Context, principal auth.Token, serverID string) (routing.ServerHardware, bool, error) {
	if _, err := s.authorizeServerView(ctx, principal, serverID); err != nil {
		return routing.ServerHardware{}, false, err
	}
	return s.routes.ServerHardwareByServer(ctx, serverID)
}

func (s *Service) validateOwnerIDs(ctx context.Context, ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	seen := map[string]struct{}{}
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if _, err := s.users.UserByID(ctx, id); err != nil {
			return nil, ErrServerOwnerInvalid
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// validateAdminGroupIDs validates the admin-group set a server is (or is
// being re-)linked into -- shared by CreateServer and SetServerAdminGroups
// (Phase B, spec 2026-08-10). rawIDs is trimmed + deduped first; an empty
// result is ErrServerAdminGroupRequired (every server needs >=1 admin group,
// regardless of the caller's scope). Each remaining id must resolve to an
// EXISTING ADMIN-tier group (else ErrServerAdminGroupInvalid); for a
// non-system principal, each must ALSO be one they may manage servers
// through for EVERY role in roles (manageGroupsForRoles: the intersection of
// the roles' manage sets, so a group where the caller holds only one of the
// rights of a dual-role server is refused -- a system-scope principal skips
// this check and may link into ANY admin-tier group). Every chosen group must
// share exactly ONE ParentGroupID -- the server's containment root -- or the
// call is rejected as ErrServerAdminGroupParentMismatch; when the caller is
// system-scope and supplied a non-empty systemGroupHint (a convenience
// cross-check, CreateServerRequest.SystemGroupID), that resolved root must
// equal it too. Returns the deduped ids (order preserved) and the resolved
// systemGroupID.
func (s *Service) validateAdminGroupIDs(ctx context.Context, principal auth.Token, rawIDs []string, systemGroupHint string, roles []string) ([]string, string, error) {
	manageGroups := func(ctx context.Context, p auth.Token) (map[string]bool, error) {
		return s.manageGroupsForRoles(ctx, p, roles)
	}
	return s.validateAdminGroupScope(ctx, principal, rawIDs, systemGroupHint, manageGroups, adminGroupSentinels{
		Required:       ErrServerAdminGroupRequired,
		Invalid:        ErrServerAdminGroupInvalid,
		ParentMismatch: ErrServerAdminGroupParentMismatch,
	})
}

// adminGroupSentinels bundles the three domain-specific error values a
// validateAdminGroupScope caller must supply, since validateAdminGroupIDs,
// validateServiceAdminGroupIDs, and validateResourceGroupAdminGroupIDs each
// return their own sentinels for the same three failure cases (Required: no
// non-empty id survived trimming; Invalid: an id doesn't resolve to an
// existing admin-tier group the caller may manage into; ParentMismatch: the
// chosen groups don't share exactly one ParentGroupID, or contradict a
// system-scope caller's systemGroupHint).
type adminGroupSentinels struct {
	Required       error
	Invalid        error
	ParentMismatch error
}

// validateAdminGroupScope is the shared implementation behind
// validateAdminGroupIDs (server), validateServiceAdminGroupIDs, and
// validateResourceGroupAdminGroupIDs -- see their doc comments for the
// policy this implements. rawIDs is trimmed + deduped first; an empty
// result is errs.Required (every caller requires >=1 admin group,
// regardless of scope). Each remaining id must resolve to an EXISTING
// ADMIN-tier group (else errs.Invalid); for a non-system principal, each
// must ALSO be one manage(ctx, principal) reports as manageable (a
// system-scope principal skips this check and may link into ANY admin-tier
// group). Every chosen group must share exactly ONE ParentGroupID -- the
// containment root -- or the call is rejected as errs.ParentMismatch; when
// the caller is system-scope and supplied a non-empty systemGroupHint (a
// convenience cross-check), that resolved root must equal it too. Returns
// the deduped ids (order preserved) and the resolved systemGroupID.
func (s *Service) validateAdminGroupScope(ctx context.Context, principal auth.Token, rawIDs []string, systemGroupHint string, manage func(context.Context, auth.Token) (map[string]bool, error), errs adminGroupSentinels) ([]string, string, error) {
	ids := make([]string, 0, len(rawIDs))
	seen := map[string]struct{}{}
	for _, raw := range rawIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, "", errs.Required
	}
	var manageGroups map[string]bool
	if !isSystem(principal) {
		var err error
		manageGroups, err = manage(ctx, principal)
		if err != nil {
			return nil, "", err
		}
	}
	systemGroupID := ""
	for i, gid := range ids {
		g, err := s.groups.UserGroupByID(ctx, gid)
		if err != nil || g.Tier != store.GroupTierAdmin {
			return nil, "", errs.Invalid
		}
		if manageGroups != nil && !manageGroups[gid] {
			return nil, "", errs.Invalid
		}
		if i == 0 {
			systemGroupID = g.ParentGroupID
		} else if g.ParentGroupID != systemGroupID {
			return nil, "", errs.ParentMismatch
		}
	}
	if isSystem(principal) {
		if hint := strings.TrimSpace(systemGroupHint); hint != "" && hint != systemGroupID {
			return nil, "", errs.ParentMismatch
		}
	}
	return ids, systemGroupID, nil
}

// serverDTO renders ONE server for principal, reading the system settings for
// itself. Every single-server path uses this; ListServers uses serverDTOWith so
// that N servers share ONE settings read. The principal only decides which
// heads its lan_address_changes name (serverLANAddressChanges); the caller has
// already authorized the server.
//
// The settings are threaded rather than re-read per server for a reason that is
// not performance (one read is ~33 us): ListServers rendered N servers from N
// independent reads, so a concurrent Save could land mid-loop and the response
// would describe server #1 under the old cert_https_switch_mode and server #100
// under the new one. One read per request makes the list internally consistent.
// cmd/gateway/app_health.go already takes exactly this shape per pass, and says
// in its own comment that it mirrors serverDTO; this makes that true.
func (s *Service) serverDTO(ctx context.Context, principal auth.Token, server routing.AIServer) (ServerDTO, error) {
	values, ok := s.systemSettingsSnapshot(ctx)
	return s.serverDTOWith(ctx, principal, server, values, ok)
}

// systemSettingsSnapshot reads the settings once, returning ok=false when there
// is no reader or the read failed. The BOOLEAN IS LOAD-BEARING and must not be
// collapsed into a nil map: tlsProxyState turns "no settings" into "unknown"
// (which keeps the operator's control visible) and would turn an empty map into
// "out_of_scope" (which hides it), because DefaultCertHTTPSSwitchMode is
// "manual". A read glitch must never hide a control -- see tlsProxyState's own
// doc and TestTLSProxyState.
func (s *Service) systemSettingsSnapshot(ctx context.Context) (map[string]string, bool) {
	if s.settings == nil {
		return nil, false
	}
	values, err := s.settings.SystemSettings(ctx)
	if err != nil {
		return nil, false
	}
	return values, true
}

func (s *Service) serverDTOWith(ctx context.Context, principal auth.Token, server routing.AIServer, values map[string]string, settingsOK bool) (ServerDTO, error) {
	ownerIDs, err := s.routes.ServerOwners(ctx, server.ID)
	if err != nil {
		return ServerDTO{}, err
	}
	owners := make([]ServerOwnerDTO, 0, len(ownerIDs))
	for _, id := range ownerIDs {
		user, err := s.users.UserByID(ctx, id)
		if err != nil {
			// owner user vanished; skip rather than fail the whole DTO
			continue
		}
		owners = append(owners, ServerOwnerDTO{ID: user.ID, Email: user.Email, DisplayName: user.DisplayName})
	}
	groupIDs, err := s.routes.ServerAdminGroups(ctx, server.ID)
	if err != nil {
		return ServerDTO{}, err
	}
	adminGroups := make([]GroupRefDTO, 0, len(groupIDs))
	for _, gid := range groupIDs {
		g, err := s.groups.UserGroupByID(ctx, gid)
		if err != nil {
			// linked group vanished; skip rather than fail the whole DTO
			continue
		}
		adminGroups = append(adminGroups, GroupRefDTO{ID: g.ID, Name: g.Name})
	}
	systemGroupName := ""
	if server.SystemGroupID != "" {
		if g, err := s.groups.UserGroupByID(ctx, server.SystemGroupID); err == nil {
			systemGroupName = g.Name
		}
	}
	return ServerDTO{
		ID: server.ID, Name: server.Name, Domain: server.Domain, ServerPathSuffix: server.ServerPathSuffix, Status: server.Status,
		HealthStatus: server.HealthStatus, Owners: owners, LastSeenAt: server.LastSeenAt, CreatedAt: server.CreatedAt,
		NetbirdEnabled: server.NetbirdEnabled, NetbirdSetupKeyID: server.NetbirdSetupKeyID,
		NetbirdGroupID: server.NetbirdGroupID,
		NetbirdPeerID:  server.NetbirdPeerID, NetbirdConnected: server.NetbirdConnected,
		NetbirdGroupIDs:             decodeNetbirdGroupIDs(server.NetbirdGroupIDs),
		NetbirdPeerManaged:          server.NetbirdPeerManaged,
		NetbirdPolicyOverride:       server.NetbirdPolicyOverride,
		NetbirdAllowPing:            server.NetbirdAllowPing,
		NetbirdPingExclude:          server.NetbirdPingExclude,
		CertificateOverride:         server.CertificateOverride,
		HTTPSSwitchOverride:         server.HTTPSSwitchOverride,
		AgentStatus:                 s.agentStatus(ctx, server, values, settingsOK),
		ClockOffsetMS:               s.agentClockOffsetMS(server.ID),
		TLSProxyState:               s.tlsProxyState(server, values, settingsOK),
		AgentPresenceTimeoutSeconds: server.AgentPresenceTimeoutSeconds,
		GPULegacyVendor:             server.GPULegacyVendor,
		GPUVendorNote:               server.GPUVendorNote,
		RuntimeMaxProcesses:         server.RuntimeMaxProcesses,
		ManagedRuntimeOnly:          server.ManagedRuntimeOnly,
		EstimatedWatts:              server.EstimatedWatts,
		IdleWatts:                   server.IdleWatts,
		PricePerKwh:                 server.PricePerKwh,
		Pue:                         server.Pue,
		PriceUnit:                   NormalizePriceUnit(server.PriceUnit),
		AdminGroups:                 adminGroups,
		SystemGroupID:               server.SystemGroupID,
		SystemGroupName:             systemGroupName,
		Roles:                       serverRolesOf(server),
		NetbirdIP:                   server.NetbirdIP,
		LANAddress:                  server.LANAddress,
		LANBindOnly:                 server.LANBindOnly,
		LANSource:                   configuredLANSource(server),
		LANInterfaceID:              server.LANInterfaceID,
		LAN:                         lanResolutionDTOOf(server),
		LANAddressChanges:           s.serverLANAddressChanges(ctx, principal, server.ID),
		RPCMemberEnabled:            server.RPCMemberEnabled,
		RPCAllowedHeadGroups:        decodeRPCHeadGroups(server.RPCAllowedHeadGroups),
		// NetbirdSetupKey / NetbirdSetupCommand are display-once and deliberately
		// NOT set here — a Get/List DTO must never carry them.
	}, nil
}

// agentClockOffsetMS returns serverID's agent clock offset in milliseconds,
// nil when unknown (no reader, or no sample since the gateway started).
func (s *Service) agentClockOffsetMS(serverID string) *int64 {
	if s.agentClockOffsets == nil {
		return nil
	}
	offset, ok := s.agentClockOffsets.ClockOffset(serverID)
	if !ok {
		return nil
	}
	ms := offset.Milliseconds()
	return &ms
}

// agentStatus derives the live 3-state agent_status for a server: "active"
// (the AgentPresenceReader says it reported within the effective per-server
// window), "inactive" (an agent token is configured but not reporting), or
// "unconfigured" (no agent token at all). Nil-safe throughout — a nil
// AgentPresence reader or an AgentTokenByServer error/miss never escalates
// past "unconfigured"/"inactive".
func (s *Service) agentStatus(ctx context.Context, server routing.AIServer, values map[string]string, settingsOK bool) string {
	status := "unconfigured"
	if _, hasToken, _ := s.routes.AgentTokenByServer(ctx, server.ID); hasToken {
		status = "inactive"
	}
	if s.agentPresence != nil {
		// The caller's snapshot, so a list of N servers does not read the settings
		// N times. Without it, this is the SECOND per-server read (tlsProxyState is
		// the other) -- and unlike that one, this one predates it.
		sysDefault := s.agentPresenceTimeoutDefault
		if settingsOK {
			sysDefault = s.AgentPresenceTimeoutSeconds(values)
		}
		window := time.Duration(routing.EffectiveAgentPresenceTimeoutSeconds(server, sysDefault, MinAgentPresenceTimeoutSeconds, MaxAgentPresenceTimeoutSeconds)) * time.Second
		if s.agentPresence.ReportingWithin(server.ID, window) {
			status = "active"
		}
	}
	return status
}

// tlsProxyState derives the four-valued tls_proxy_state for a server:
// "out_of_scope" (the gateway runs no TLS proxy here at all), "proxy" (the
// agent reports it is running one), "agent_off" (the agent reports it is not),
// or "unknown" (nothing recent enough to say).
//
// It is a DURABLE FLOOR with a VOLATILE UPGRADE, shaped like agentStatus and
// MeshTLSPendingServers: the stored scope (a server column plus a stored
// setting) establishes what can be known across a restart, and the in-RAM
// certificate report only ever refines the WORDING on top of it.
//
// THE NIL-SAFETY RULE IS INVERTED relative to agentStatus, and that inversion
// is the point rather than an oversight. There the pessimistic floor is the
// RESTRICTIVE value; here the pessimistic floor ("unknown") is the one that
// KEEPS THE CONTROL VISIBLE. A missing reader, a settings glitch, an
// unrecognised mode — none of them may hide an operator's own switch, so every
// one of them returns "unknown" and never "out_of_scope".
//
// WHY SCOPE IS THE GATE AND cert_mode IS NOT. Only "out_of_scope" hides the
// control in the portal, and it is the only value that can be trusted to:
// AgentProxyRoutes returns an empty route set for an out-of-scope server
// whatever the agent's mode, and both of httpsSwitchInScope's inputs
// (server.HTTPSSwitchOverride, cert_https_switch_mode) are stored, so the gate
// cannot vanish after a restart. The cert report cannot carry that weight —
// AgentCertReportRegistry is an in-RAM map built empty at startup, and it DROPS
// a report carrying neither a leaf nor CA fingerprints unless the mode is
// "off". So absence is reachable twice: after every gateway restart, and on a
// freshly-provisioned proxy-mode agent before its first certificate — precisely
// when an operator is most likely to be reaching for this control. Hence
// "agent_off" and "unknown" are POSITIVE/ABSENT observations that change the
// sentence shown, never the visibility.
func (s *Service) tlsProxyState(server routing.AIServer, values map[string]string, settingsOK bool) string {
	// settingsOK false covers BOTH "no reader" and "the read failed" -- kept as an
	// explicit boolean rather than a nil map, because an empty map would resolve
	// to the "manual" default and hence to "out_of_scope", hiding the control on a
	// transient glitch. A read glitch must NEVER hide a control.
	if !settingsOK {
		return "unknown"
	}
	if !httpsSwitchInScope(server, CertHTTPSSwitchMode(values)) {
		return "out_of_scope"
	}
	if s.agentCertReports == nil {
		return "unknown"
	}
	_, _, mode, _, _, ok := s.agentCertReports.CertReport(server.ID)
	if !ok {
		return "unknown"
	}
	switch mode {
	case "proxy":
		return "proxy"
	case "off", "files":
		return "agent_off"
	default:
		// A report whose mode the ingest sanitizer dropped, or that carried none,
		// says nothing ABOUT the mode. It is not evidence of "off".
		return "unknown"
	}
}

// decodeNetbirdGroupIDs tolerantly decodes the opaque netbird_group_ids column
// (canonical JSON [{"id","name"}]) into DTO refs. It ALWAYS returns a non-nil
// slice — an empty/malformed value yields [] (never an error, never null), so a
// bad blob can never fail the whole server DTO.
func decodeNetbirdGroupIDs(raw string) []NetbirdGroupRefDTO {
	out := make([]NetbirdGroupRefDTO, 0)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var refs []NetbirdGroupRefDTO
	if err := json.Unmarshal([]byte(raw), &refs); err != nil {
		return out
	}
	out = append(out, refs...)
	return out
}

func normalizeServerStatus(raw string) (string, error) {
	status := strings.TrimSpace(raw)
	if status == "" {
		return routing.ServerStatusActive, nil
	}
	switch status {
	case routing.ServerStatusActive, routing.ServerStatusDisabled, routing.ServerStatusMaintenance:
		return status, nil
	default:
		return "", ErrServerStatusInvalid
	}
}

type mappingView struct {
	server  routing.AIServer
	app     routing.Application
	mapping routing.ModelMapping
}

// activeMappingViews returns every active mapping whose application is active
// and whose server is selectable (active + not unhealthy).
func (s *Service) activeMappingViews(ctx context.Context) ([]mappingView, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	servers = aiRoleServers(servers)
	views := make([]mappingView, 0)
	for _, server := range servers {
		if server.Status != routing.ServerStatusActive || server.HealthStatus == routing.HealthUnhealthy {
			continue
		}
		apps, err := s.routes.ApplicationsByServer(ctx, server.ID)
		if err != nil {
			return nil, err
		}
		for _, app := range apps {
			if app.Status != routing.ServerStatusActive {
				continue
			}
			// Exclude applications whose reachability probe is currently
			// failing. This single gate makes Models(), ModelsForFlavor() (all
			// /v1/models flavors), dashboardRouteData(), and ManageModels() drop
			// the unreachable app's models together, since all read (directly or
			// via visibleMappingViews) activeMappingViews.
			if s.reachability != nil && !s.reachability.Reachable(app.ID) {
				continue
			}
			mappings, err := s.routes.MappingsByApplication(ctx, app.ID)
			if err != nil {
				return nil, err
			}
			for _, mapping := range mappings {
				if mapping.Status != routing.ServerStatusActive {
					continue
				}
				views = append(views, mappingView{server: server, app: app, mapping: mapping})
			}
		}
	}
	return views, nil
}

// visibleMappingViews returns activeMappingViews() filtered down to the
// mappings whose offering server the given principal is allowed to USE under
// resource-group provisioning (Resource Groups Phase 2 — Task 4). It is a
// thin wrapper: activeMappingViews itself stays token-less (it still feeds the
// ONE admin/internal caller that must NOT be principal-filtered —
// ManageModels(), the admin management surface — directly), and this wrapper
// is consulted by every OTHER, principal-reachable usage-facing surface
// (Models(), ModelsForFlavor(), dashboardRouteData() — the last one fixed in
// Fix round 1 below, since it leaked the exact model-name+host pair the other
// two surfaces hide, to any gateway:use token via GET /api/portal/dashboard)
// so a model/route offered exclusively by a server the principal may not use
// disappears from what it sees — BEFORE the model-group overlay + the
// shown/hidden/locked suppression run (for Models()/ModelsForFlavor()), so
// both cascade correctly (a group whose only viable member sits on a
// disallowed server loses that member too).
//
// One AllowedServerIDs call per invocation (deduped server ids across the
// whole view set) — no N+1, via the generic filterByAllowedServers (see
// service_visibility_filter.go; also used by filterAllowedModelServerRows and
// FilterAllowedGroupModelServerRows). A store error from the underlying
// activeMappingViews propagates unchanged; a store error from
// AllowedServerIDs itself propagates here too (failOpen=false) — it already
// fails safe per its own documented direction (opt-in leans allow,
// deny-by-default leans deny), so it is never treated as fatal by its
// callers either.
//
// VISIBILITY-SURFACE MATRIX — every model/server-facing surface reachable by
// a non-admin gateway:use principal, and which of the three independent
// filters/overlays it applies: (a) the resource-group AllowedServerIDs filter
// this function (or a sibling built on the same filterByAllowedServers core)
// implements, (b) the model_settings hidden/locked suppression —
// modelGroupOverlay's suppress set for Models()/ModelsForFlavor() (applies to
// plain models AND groups alike), and the same underlying read
// (modelVisibilityByLower) applied directly, principal-gated on
// !isAdmin(...), by dashboardRouteData() and ModelServers() — and (c) the
// PER-TOKEN override-alias overlay (applyOverrideAliases: add each Offer
// rule's requested name, drop each HideTarget rule's target), which unlike
// (a)/(b) is not a filter at all but a per-principal RENAMING of the listing,
// and is therefore applied LAST, over the finished result of (a) and (b):
//
//	Surface                                        (a) resource-group                          (b) hidden/locked                           (c) per-token alias overlay
//	Models()                                       yes — visibleMappingViews                   yes — modelsResponse(suppress=true)         yes — modelsResponse, suppress==true only
//	                                                                                                                                       (plus the alias's loaded/offered/context/
//	                                                                                                                                        vision/is-group row data, copied from
//	                                                                                                                                        the target so the alias row looks like it)
//	ModelsForFlavor() (ids-only per-flavor list;   yes — visibleMappingViews                   yes — modelFlavorSets (unconditional)       yes — flavorSetsFromViews (unconditional)
//	  the reference /anthropic/v1/models and
//	  /v1/models, which read Models(), are pinned to)
//	ModelServers() + its SSE variant                yes — filterAllowedModelServerRows          yes — principal-aware, admin bypass         no — keyed by a REAL model name; an alias
//	  (handlePortalModelServers /                                                                                                              is not one, and the name it hides stays
//	   handlePortalModelServersEvents)                                                                                                          fully callable (see below)
//	model-group-servers                             yes — per-member ModelServers, PLUS         yes — inherited: every row comes            no — same reason
//	  (handlePortalModelGroupServers)                    FilterAllowedGroupModelServerRows           from a per-member ModelServers call
//	                                                     (defense-in-depth re-check)
//	dashboardRouteData()                            yes — visibleMappingViews                   yes — principal-aware, admin bypass         no — same reason
//	  (GET /api/portal/dashboard, "Live Model
//	   Routes" table)
//	ModelOfferingFor().Callable                     yes — filterVisibleMappingViews             locked ONLY (hidden stays: display-only)    no — an alias is not a routable name
//	ModelOfferingFor().Existing                     no  — deliberately unfiltered               no  — deliberately unsuppressed             no
//
// (ModelOfferingFor has NO listing set, deliberately. It used to carry an
// `Offered` field that applied all three columns exactly as
// ModelsForFlavor()'s row above does — a second copy of that row's answer,
// with no reader. The listing surfaces in this table ARE the listing; the
// offering answers only "can this token route to this name" (Callable) and
// "does this name exist at all" (Existing), which no row above answers.)
//
// (Models(), ModelsForFlavor() and dashboardRouteData() additionally carry the
// principal's vendor-account models (its own and the ones shared with it), the
// vendor overlay of external vendor accounts: ownVendorAccountModels is the one
// source they all read, enumerated by the routing grant, and a
// vendor model is never subject to column (b), which is a gateway-wide setting
// on self-hosted models.)
//
// (ManageModels(), the admin-only management surface, applies NONE of the
// three by design: an admin managing visibility/groups must see every active
// mapping regardless of resource-group provisioning, its own hidden/locked
// state, or one particular token's aliases — see ManageModels's own
// doc-comment.)
//
// (A token with the claude_model_aliases setting gets a second, GENERATED kind
// of (c): one anthropic-local-<hash> alias row per eligible local model/group,
// added next to its target by Models() and ModelsForFlavor() and never by
// ManageModels(). Where they are derived from, and why a hidden, locked,
// vendor-served, images-only or Messages-disabled name never gets one, is
// claudeAliasesFromListing's contract.)
//
// (c) is a DISPLAY overlay and never an access control. HideTarget removes a
// name from one token's listing; that same name keeps routing normally for
// that same token, exactly as a model_settings "hidden" name does. The set
// that answers "what can this principal actually reach" is
// ModelOffering.Callable, never any listing above.
//
// CLOSED (security-policy — this row used to be a TODO here): ModelServers,
// its SSE variant, and model-group-servers used to apply ONLY the
// resource-group filter, never the hidden/locked suppression
// Models()/ModelsForFlavor() apply — a gateway:use principal who already knew
// (or guessed) a hidden or locked model's exact name could still list its
// serving rows via GET /api/portal/model-servers?name=<model>, even though
// that same model was dropped from the listing/picker they would otherwise
// discover it through. dashboardRouteData() had the identical gap. Both now
// apply the SAME suppression, gated on !isAdmin(principal): a non-admin gets
// an empty ModelServers slice (indistinguishable from an unknown model) and
// no dashboard route for a hidden/locked model name; an admin (the
// ModelServersSection management flow) is completely unaffected, exactly like
// ManageModels(). This is a portal-listing-surface fix only — the separate
// routing/resolver enforcement layer (hidden still resolves on a direct
// request, locked still ErrNoModelRoute) is untouched.
func (s *Service) visibleMappingViews(ctx context.Context, token auth.Token) ([]mappingView, error) {
	views, err := s.activeMappingViews(ctx)
	if err != nil {
		return nil, err
	}
	return s.filterVisibleMappingViews(ctx, token, views)
}

// filterVisibleMappingViews is visibleMappingViews's filter half, applied to
// views the caller has already fetched. It exists so ModelOfferingFor — which
// needs BOTH the unfiltered and the filtered set from one traversal — applies
// the identical filter rather than a copy of this call that could drift from
// it.
func (s *Service) filterVisibleMappingViews(ctx context.Context, token auth.Token, views []mappingView) ([]mappingView, error) {
	return filterByAllowedServers(ctx, s.AllowedServerIDs, token, views, func(v mappingView) string { return v.server.ID }, false)
}

// knownAPIFlavors is the sorted set of coarse API flavors a model listing can
// carry, the images and audio flavors included: perNameFlavors asks its rule
// about each of them, so a flavor missing here is a flavor no listing reports --
// an images-only or audio-only model would reach the chat with no flavors at
// all. A model carries the ones dispatch serves it under
// (routing.MappingServesAPIFlavor), and each per-flavor listing
// (/anthropic/v1/models and /v1/models, narrowed from the Models() rows, and
// the ids-only ModelsForFlavor they are pinned against) asks for its OWN
// flavor, so an images-only or audio-only model never appears in a text
// listing.
//
// The seed fallback does not read this set; see seedAPIFlavors.
var knownAPIFlavors = []string{routing.APIFlavorAnthropic, routing.APIFlavorDecisions, routing.APIFlavorOpenAI, routing.APIFlavorOpenAIAudio, routing.APIFlavorOpenAIImages}

// seedAPIFlavors is the sorted set of flavors the seed models (the
// unconfigured-routing-store fallback) expose. The seeds are TEXT models, and
// openai_images and openai_audio are opt-in everywhere, so this is deliberately
// not knownAPIFlavors: a seed that claimed images or speech would be offered for
// requests it cannot serve.
var seedAPIFlavors = []string{routing.APIFlavorAnthropic, routing.APIFlavorOpenAI}

// isSeedAPIFlavor reports whether the seed models are offered on flavor.
func isSeedAPIFlavor(flavor string) bool {
	return slices.Contains(seedAPIFlavors, flavor)
}

// modelFlavorSets maps each name this principal is OFFERED to the set of known
// API flavors that expose it. That is three layers, in order: per name, the
// union of the flavors dispatch serves its mappings under
// (routing.MappingServesAPIFlavor, folded by perNameFlavors) across the active
// mapping views VISIBLE to the principal (see visibleMappingViews), then the
// model-group overlay (active groups added by flavor union, hidden/locked
// names dropped), then the PER-TOKEN override-alias overlay — each Offer
// rule's requested name added with its target's flavors, each HideTarget
// rule's target removed (applyOverrideAliases) — and last, for a token with the
// claude_model_aliases setting, its GENERATED Claude aliases, each added next to
// its target with the target's flavors (applyGeneratedClaudeAliases).
//
// So the result is a LISTING, per principal AND per token, not a set of names
// the principal may reach: an alias in it is rewritten before routing and is
// not routable under that name, while a name the last two layers removed stays
// fully callable. ModelOffering.Callable is the set that answers reach.
//
// Drives ModelsForFlavor(), the ids-only per-flavor list. That list is the
// REFERENCE the HTTP listings are pinned against, not their production source:
// /anthropic/v1/models, /v1/models and /api/v1/models all list from the portal
// Models() overview (narrowed by flavor), which builds its own view via
// modelsResponse, applying the same three layers (see the VISIBILITY-SURFACE
// MATRIX on visibleMappingViews) and the generated Claude aliases' metadata.
func (s *Service) modelFlavorSets(ctx context.Context, token auth.Token) (map[string]map[string]struct{}, error) {
	// The vendor model set is read once and feeds both the generated-alias
	// derivation inside modelFlavorSetsWithPreSuppress (which fails closed on
	// !vendorLoaded) and the overlay below (which takes the set as it is: fail open).
	vendor, vendorLoaded := s.vendorModelFlavorSets(ctx, token)
	sets, _, err := s.modelFlavorSetsWithPreSuppress(ctx, token, vendor, vendorLoaded)
	if err != nil {
		return sets, err
	}
	// Vendor overlay: fold in the principal's vendor-account models (its own and
	// the ones shared with it; Milestone 3 and #183) so the per-flavor listings
	// (/v1/models, the Anthropic list, and the
	// ModelsForFlavor reference they are pinned against) advertise exactly what
	// resolveVendorAccount will dispatch for them. Applied here, on
	// the public method ModelsForFlavor consumes, rather than inside
	// modelFlavorSetsWithPreSuppress, so the override-alias overlay's preSuppress
	// stays the pure server/group composition. The unknown-model redirect needs
	// the same vendor models in its reachability set, but gets them a different
	// way — folded straight into ModelOffering.Callable/Existing in
	// ModelOfferingFor — because treating a routable vendor model as unknown
	// would reroute it to the fallback.
	overlayVendorModels(sets, vendor)
	return sets, nil
}

// modelFlavorSetsWithPreSuppress is modelFlavorSets plus the second map its
// override-alias overlay needs: preSuppress, the same per-name flavor map taken
// BEFORE the hidden/locked names were dropped (and carrying every active group
// regardless of the group name's own visibility).
//
// The overlay reads flavors from preSuppress on purpose: a target suppressed by
// model_settings is not listed under its own name but stays callable, and an
// explicitly offered alias is a DIFFERENT name that does not reveal it — so the
// alias must still be able to inherit that target's flavors. See
// applyOverrideAliases in service_model_offering.go.
//
// preSuppress is safe to hand out as a per-token ACCESS set, and
// ModelOfferingFor does exactly that (ModelOffering.Callable): everything a
// principal may not REACH is already absent from it — visibleMappingViews's
// server allowlist and resource-group provisioning ran before it was built —
// while the only thing it still carries that `sets` does not is what
// model_settings merely hides from DISPLAY, which stays callable. It is not an
// offering, though: never use it to answer "what does this principal see".
//
// vendor and vendorLoaded are the token's vendor model set and its completeness
// flag (vendorModelFlavorSets), read by the caller, which also needs the set for
// the vendor overlay; see claudeAliasesFromListing.
func (s *Service) modelFlavorSetsWithPreSuppress(ctx context.Context, token auth.Token, vendor map[string]map[string]struct{}, vendorLoaded bool) (sets, preSuppress map[string]map[string]struct{}, err error) {
	views, err := s.visibleMappingViews(ctx, token)
	if err != nil {
		return nil, nil, err
	}
	// Fail open on an overlay store error, exactly as before: proceed WITHOUT
	// groups and WITHOUT the hidden/locked suppression rather than blank the
	// model list. ModelOfferingFor is the one caller that cannot fail open (a
	// missing group name would read as "no such model"); it loads the inputs
	// itself and treats the error as fatal.
	var overlay *groupOverlayInputs
	if loaded, gErr := s.loadGroupOverlayInputs(ctx); gErr == nil {
		overlay = &loaded
	}
	sets, preSuppress = baseFlavorSets(views, s.runtimeSpecIndexForViews(ctx, views), overlay, token.DecisionsEmulation)
	// The generated Claude aliases come from the ALIAS-FREE sets just composed, so
	// they are derived before the manual override overlay adds or removes a name,
	// and they fail closed when the overlay was unavailable (overlay == nil: no
	// hidden/locked suppression happened, so the sets cannot be trusted to say
	// what is offered) or when the vendor set was incomplete (!vendorLoaded: the
	// shadow exclusion cannot be trusted). Both overlays then apply in the order
	// flavorSetsFromViews documents, the generated one last.
	generated, diagnostics := claudeAliasesFromListing(token, sets, preSuppress, vendor, overlay != nil, vendorLoaded)
	logClaudeAliasDiagnostics(diagnostics)
	applyOverrideAliases(sets, preSuppress, token.ModelOverrideRules)
	applyGeneratedClaudeAliases(sets, preSuppress, generated)
	return sets, preSuppress, nil
}

// flavorRule is the per-mapping flavor predicate perNameFlavors folds:
// routing.MappingServesAPIFlavor (the served rule, which every listing and
// ModelOffering.Callable read) or routing.MappingHasAPIFlavor (its flavor
// half, which ModelOffering.Existing reads).
type flavorRule func(app routing.Application, eff routing.EffectiveSpecFields, flavor string) bool

// servedFlavorRule is routing.MappingServesAPIFlavor as a flavorRule for a
// listing whose emulate decision routes (#380) count as served exactly when
// emulationAllowed (the token's DecisionsEmulation opt-in).
func servedFlavorRule(emulationAllowed bool) flavorRule {
	return func(app routing.Application, eff routing.EffectiveSpecFields, flavor string) bool {
		return routing.MappingServesAPIFlavor(app, eff, flavor, emulationAllowed)
	}
}

// perNameFlavors is the one per-name flavor fold: it maps each mapping view's
// gateway model name to the KNOWN API flavors under which rule admits at least
// one of its mappings, given that mapping's effective flavors and modes
// (runtimeSpecIndex.effective). idx must cover every view. Every name among
// views is a key, even when no flavor admits it: such a name is still an
// offerable model and group member, whose listing row carries no flavor.
//
// For an application whose spec read failed the fold reads the application's
// own flavors and messages mode, the fail-open direction: a store blip must
// neither hide its models from a listing nor shrink Existing, which would make
// the unknown-model redirect reroute requests for names that exist.
func perNameFlavors(views []mappingView, idx runtimeSpecIndex, rule flavorRule) map[string]map[string]struct{} {
	sets := make(map[string]map[string]struct{})
	for _, view := range views {
		name := view.mapping.GatewayModelName
		set, ok := sets[name]
		if !ok {
			set = make(map[string]struct{})
			sets[name] = set
		}
		eff := idx.effective(view)
		for _, flavor := range knownAPIFlavors {
			if rule(view.app, eff, flavor) {
				set[flavor] = struct{}{}
			}
		}
	}
	return sets
}

// flavorSetsFromViews is the store-free composition half of
// modelFlavorSetsWithPreSuppress: it turns already-fetched mapping views and
// already-loaded overlay inputs into the finished listing. A nil overlay means
// the group/visibility inputs were unavailable — the fail-open path, which
// yields the plain per-model sets with neither groups nor suppression.
//
// Each name's flavors are the ones dispatch serves it under
// (routing.MappingServesAPIFlavor), read through idx, which must cover every
// view.
//
// Factored out so ModelOfferingFor can compose the same listing from views it
// has already read, instead of walking the mapping store a second time.
//
// It carries the token's MANUAL override aliases only. The GENERATED Claude
// aliases (the token's claude_model_aliases setting) need a vendor-account read,
// so they are not composed here: modelFlavorSetsWithPreSuppress derives them from
// baseFlavorSets and overlays them itself. ModelOfferingFor, which reads only
// preSuppress, never wants them: an alias is not a routable name.
func flavorSetsFromViews(views []mappingView, idx runtimeSpecIndex, overlay *groupOverlayInputs, token auth.Token) (sets, preSuppress map[string]map[string]struct{}) {
	sets, preSuppress = baseFlavorSets(views, idx, overlay, token.DecisionsEmulation)
	// Per-token override aliases (offered requested names + hidden targets).
	// Last, so it overlays the finished listing: a name the token explicitly
	// offers survives the group/visibility suppression above.
	applyOverrideAliases(sets, preSuppress, token.ModelOverrideRules)
	return sets, preSuppress
}

// baseFlavorSets is the ALIAS-FREE half of flavorSetsFromViews: the per-name
// flavors dispatch serves, the group overlay and the hidden/locked suppression,
// with no per-token alias of any kind applied. Its sets are what the generated
// Claude aliases are derived from (claudeAliasEligible), so a manual or a
// generated alias can never become the target of one.
//
// emulationAllowed is the token's decisions_emulation opt-in: without it a
// mapping whose decision endpoints are each emulate or off is not listed under
// the decisions flavor (servedFlavorRule).
func baseFlavorSets(views []mappingView, idx runtimeSpecIndex, overlay *groupOverlayInputs, emulationAllowed bool) (sets, preSuppress map[string]map[string]struct{}) {
	sets = perNameFlavors(views, idx, servedFlavorRule(emulationAllowed))
	preSuppress = make(map[string]map[string]struct{}, len(sets))
	for name, flavors := range sets {
		preSuppress[name] = flavors
	}
	// Model-group offering overlay (spec §4a/§4b): add active groups (flavor
	// union) and drop hidden/locked models, so /v1/models + per-flavor discovery
	// include groups and hide non-shown models. This is ALWAYS the inference list,
	// so a hidden/locked GROUP is skipped here too (mirrors the suppressed path in
	// modelsResponse).
	if overlay != nil {
		entries, suppress := buildGroupOverlay(*overlay, sets)
		for name := range suppress {
			delete(sets, name)
		}
		for _, e := range entries {
			// A group name is an override target like any model name, so it
			// belongs in preSuppress even when the group itself is not offered.
			preSuppress[e.Name] = e.Flavors
			if e.Visibility != "shown" {
				continue
			}
			sets[e.Name] = e.Flavors
		}
	}
	return sets, preSuppress
}

// modelVisibilityByLower returns every model_settings row's visibility keyed
// by the lowercased, trimmed gateway_model_name (case-insensitive lookup).
// This is the ONE place that reads model_settings for hidden/locked
// suppression purposes; modelGroupOverlay (Models()/ModelsForFlavor()'s
// suppress set), dashboardRouteData(), and ModelServers() all go through it —
// see the VISIBILITY-SURFACE MATRIX doc-comment above (on visibleMappingViews).
func (s *Service) modelVisibilityByLower(ctx context.Context) (map[string]string, error) {
	settings, err := s.routes.ModelSettings(ctx)
	if err != nil {
		return nil, err
	}
	visByLower := make(map[string]string, len(settings))
	for _, st := range settings {
		visByLower[strings.ToLower(strings.TrimSpace(st.GatewayModelName))] = st.Visibility
	}
	return visByLower, nil
}

// isHiddenOrLocked reports whether a model_settings visibility value is one
// of the two values a non-admin, usage-facing surface must suppress (a
// missing/empty value, e.g. no settings row, is "shown" and never matches).
func isHiddenOrLocked(visibility string) bool {
	return visibility == "hidden" || isLocked(visibility)
}

// isLocked reports whether a model_settings visibility makes a name GROUP-ONLY.
// This is the ONE of the two suppression values that is a real ACCESS boundary
// rather than a display switch: gateway.GroupRegistry.DirectAllowed returns
// false for "locked", and routing.Resolver turns that into
// routing.ErrNoModelRoute — for a group name exactly as for a model name (a
// locked group is "not directly requestable"; a locked model is "group-only,
// requested directly"). "hidden", by contrast, only removes a name from
// listings and still routes perfectly under that same name.
//
// ModelOffering.Callable is the caller that needs the two kept apart: it keeps
// hidden names and drops locked ones.
func isLocked(visibility string) bool {
	return visibility == "locked"
}

// groupOverlayEntry is one active model group's contribution to the offered
// listing: the synthetic gateway model NAME to add, the UNION of its offerable
// members' flavor sets, its offerable members in priority order (the first is the
// highest-priority available member, used for group loaded-state), and the group
// NAME's own visibility from model_settings ("shown" | "hidden" | "locked";
// "shown" when no setting row exists). A hidden/locked group is dropped from the
// suppressed (inference/chat) listing but stays a full computed entry so the admin
// management path (suppress==false) still sees it.
type groupOverlayEntry struct {
	Name                    string
	Flavors                 map[string]struct{}
	OrderedOfferableMembers []string
	Visibility              string
	// LoadedOnly carries the group's loaded_only selection setting so the
	// group's reported loaded-state (see groupLoaded in modelsResponse) can
	// use the union of ALL offerable members' loaded state, not just the
	// highest-priority one -- because for a loaded_only group ANY of them is
	// what will actually be served.
	LoadedOnly bool
}

// modelGroupOverlay computes the model-group additions and the model-visibility
// suppression set to overlay onto the offered-model listing (spec §4a/§4b).
//
// perNameFlavors is a per-name flavor map, built by perNameFlavors over the
// caller's views; its keys are exactly the currently OFFERABLE gateway model
// names. It is read-only (never mutated here).
//
// Returns, for every ACTIVE group with at least one offerable member, an entry
// with the flavor UNION and the offerable members in priority order; plus
// suppress, the set of offerable names whose model_settings.visibility is
// "hidden" or "locked" (matched case-insensitively; the returned names are the
// actual keys as they appear in perNameFlavors). A member's own visibility does
// NOT affect a group's flavors/availability — a hidden/locked model is still a
// full member.
//
// On any store read error it returns (nil, nil, err) so callers can fail open
// (proceed WITHOUT groups/suppression); an offering glitch must never blank the
// model list.
//
// It is the load-plus-build convenience wrapper over loadGroupOverlayInputs and
// buildGroupOverlay. A caller that needs the overlay for TWO different
// perNameFlavors maps (ModelOfferingFor: one token-filtered, one not) loads the
// inputs once and builds twice instead — the store reads do not depend on
// perNameFlavors at all.
func (s *Service) modelGroupOverlay(ctx context.Context, perNameFlavors map[string]map[string]struct{}) ([]groupOverlayEntry, map[string]struct{}, error) {
	in, err := s.loadGroupOverlayInputs(ctx)
	if err != nil {
		return nil, nil, err
	}
	entries, suppress := buildGroupOverlay(in, perNameFlavors)
	return entries, suppress, nil
}

// groupOverlayInputs is everything modelGroupOverlay reads from the store: the
// groups themselves, the per-name visibility, and the flatten graph. None of it
// depends on the perNameFlavors map the overlay is computed against, which is
// why it can be loaded once and reused for several of them.
type groupOverlayInputs struct {
	groups     []routing.ModelGroup
	visByLower map[string]string
	// graph is keyed by lowercased, trimmed gateway_model_name, so a nested
	// subgroup member is recognizable as a group and flattens via ITS OWN
	// traversal strategy (routing.FlattenGroup).
	graph map[string]routing.FlatGroup
}

// loadGroupOverlayInputs performs the overlay's store reads: ModelGroups, the
// shared modelVisibilityByLower, and one GroupMembersByGroup per group.
func (s *Service) loadGroupOverlayInputs(ctx context.Context) (groupOverlayInputs, error) {
	groups, err := s.routes.ModelGroups(ctx)
	if err != nil {
		return groupOverlayInputs{}, err
	}
	// Per-model visibility keyed by lowercased name (case-insensitive lookup) —
	// the shared read modelVisibilityByLower also backs the other
	// principal-aware hidden/locked suppression sites (dashboardRouteData,
	// ModelServers; see the VISIBILITY-SURFACE MATRIX above, on
	// visibleMappingViews).
	visByLower, err := s.modelVisibilityByLower(ctx)
	if err != nil {
		return groupOverlayInputs{}, err
	}
	graph, err := s.groupFlattenGraph(ctx, groups)
	if err != nil {
		return groupOverlayInputs{}, err
	}
	return groupOverlayInputs{groups: groups, visByLower: visByLower, graph: graph}, nil
}

// groupFlattenGraph builds the flatten graph from ALL groups (active flag
// preserved per-group) plus each group's ordered members, keyed by lowercased,
// trimmed gateway_model_name: one GroupMembersByGroup read per group. It is the
// graph routing.FlattenGroup walks, shared by the model-group overlay and the
// portal voices route's group expansion (ModelVoiceMappingIDs).
func (s *Service) groupFlattenGraph(ctx context.Context, groups []routing.ModelGroup) (map[string]routing.FlatGroup, error) {
	graph := make(map[string]routing.FlatGroup, len(groups))
	for _, g := range groups {
		ms, err := s.routes.GroupMembersByGroup(ctx, g.ID)
		if err != nil {
			return nil, err
		}
		graph[strings.ToLower(strings.TrimSpace(g.GatewayModelName))] = routing.FlatGroup{
			Traversal: g.Traversal,
			Members:   ms,
			Active:    g.Status == routing.ServerStatusActive,
		}
	}
	return graph, nil
}

// buildGroupOverlay is modelGroupOverlay's pure half: it touches no store and
// derives the entries and the suppress set from already-loaded inputs and one
// perNameFlavors map. See modelGroupOverlay for the contract.
func buildGroupOverlay(in groupOverlayInputs, perNameFlavors map[string]map[string]struct{}) ([]groupOverlayEntry, map[string]struct{}) {
	suppress := suppressedOfferableNames(perNameFlavors, in.visByLower)
	entries := make([]groupOverlayEntry, 0)
	for _, group := range in.groups {
		if group.Status != routing.ServerStatusActive {
			continue
		}
		// Defensive: a group NAME is globally unique against models, but never
		// double-add a name that already keys the model map.
		if _, exists := perNameFlavors[group.GatewayModelName]; exists {
			continue
		}
		// Flatten the group's (possibly nested) subgroups into the ordered,
		// de-duplicated leaf-MODEL member names reachable from it.
		flat := routing.FlattenGroup(group.GatewayModelName, in.graph)
		ordered, flavors := offerableGroupMembers(flat, perNameFlavors)
		if len(ordered) == 0 {
			continue // no offerable member → the group is not offered
		}
		entries = append(entries, groupOverlayEntry{
			Name:                    group.GatewayModelName,
			Flavors:                 flavors,
			OrderedOfferableMembers: ordered,
			Visibility:              visibilityOrShown(in.visByLower, group.GatewayModelName),
			LoadedOnly:              group.LoadedOnly,
		})
	}
	return entries, suppress
}

// suppressedOfferableNames returns the offerable names whose model_settings
// visibility is hidden or locked — buildGroupOverlay's suppress set. Keyed by
// the actual name as it appears in perNameFlavors so callers can delete it.
func suppressedOfferableNames(perNameFlavors map[string]map[string]struct{}, visByLower map[string]string) map[string]struct{} {
	suppress := make(map[string]struct{})
	for name := range perNameFlavors {
		if isHiddenOrLocked(visByLower[strings.ToLower(strings.TrimSpace(name))]) {
			suppress[name] = struct{}{}
		}
	}
	return suppress
}

// offerableGroupMembers reduces a group's flattened leaf-member names to the
// ones that are currently offerable — in the same priority order — and returns
// the UNION of their API flavors alongside. A member's own visibility does NOT
// come into it: a hidden/locked model is still a full member (see
// modelGroupOverlay). An empty ordered slice means the group has no offerable
// member at all, which is what makes it not offered.
func offerableGroupMembers(flat []string, perNameFlavors map[string]map[string]struct{}) ([]string, map[string]struct{}) {
	flavors := make(map[string]struct{})
	ordered := make([]string, 0, len(flat))
	for _, memberName := range flat {
		memberFlavors, ok := perNameFlavors[memberName]
		if !ok {
			continue // leaf member is not currently offerable
		}
		ordered = append(ordered, memberName)
		for f := range memberFlavors {
			flavors[f] = struct{}{}
		}
	}
	return ordered, flavors
}

// visibilityOrShown looks a name's own model_settings visibility up
// case-insensitively, defaulting to "shown" when no setting row exists. It is
// used for a GROUP name too, because a group name lives in model_settings just
// like a model name.
func visibilityOrShown(visByLower map[string]string, name string) string {
	if v := visByLower[strings.ToLower(strings.TrimSpace(name))]; v != "" {
		return v
	}
	return "shown"
}

func sortedFlavorSet(set map[string]struct{}) []string {
	return sortedStringSet(set)
}

// sortedStringSet returns the keys of a string set as a sorted slice.
func sortedStringSet(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// seedFlavorsSorted returns a copy of seedAPIFlavors for one seed model's DTO.
func seedFlavorsSorted() []string {
	return append([]string(nil), seedAPIFlavors...)
}

// seedModelNames are the fallback models when no routing store is configured.
var seedModelNames = []string{"gpt-oss-20b", "qwen-coder"}

// ModelsForFlavor returns the sorted gateway model names listed on the given
// API flavor: the names dispatch serves under it (routing.MappingServesAPIFlavor
// -- the application declares the flavor, and the mapping's effective flavors
// and messages mode admit it: a runtime spec's for an agent-launched mapping
// with a spec row, the application's own otherwise), plus the group and
// override-alias overlays of modelFlavorSets, filtered to the models the
// given principal is allowed to see under resource-group provisioning
// (Resource Groups Phase 2).
// It reads the runtime specs of the views it lists (runtimeSpecIndexForViews).
// Falls back to the seed models (which expose the text flavors,
// seedAPIFlavors) when no routing store is configured.
//
// This is the ids-only reference of the per-flavor listings, not their
// production source: the gateway's /v1/models, /api/v1/models and
// /anthropic/v1/models list from Models() rows narrowed by flavor (they need
// each row's metadata), and tests pin that the ids they list are exactly what
// this returns for the same token and flavor.
func (s *Service) ModelsForFlavor(ctx context.Context, token auth.Token, flavor string) []string {
	if s.routes != nil {
		if sets, err := s.modelFlavorSets(ctx, token); err == nil {
			ids := make([]string, 0, len(sets))
			for id, set := range sets {
				if _, ok := set[flavor]; ok {
					ids = append(ids, id)
				}
			}
			sort.Strings(ids)
			return ids
		}
	}
	if isSeedAPIFlavor(flavor) {
		return append([]string(nil), seedModelNames...)
	}
	return []string{}
}

// AuthorizeRunAsToken verifies the given token id belongs to the principal, is
// active, and has the gateway:use scope, returning a run-as auth token.
func (s *Service) AuthorizeRunAsToken(ctx context.Context, principal auth.Token, tokenID string) (auth.Token, error) {
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" {
		return auth.Token{}, ErrTokenRequired
	}
	record, err := s.tokens.TokenByID(ctx, tokenID)
	if err != nil {
		return auth.Token{}, ErrTokenForbidden
	}
	if record.UserID != principal.UserID || record.Status != store.TokenStatusActive {
		return auth.Token{}, ErrTokenForbidden
	}
	if record.ExpiresAt != nil && !record.ExpiresAt.After(s.clock().UTC()) {
		return auth.Token{}, ErrTokenForbidden
	}
	scopes := parseScopes(record.Scopes)
	runAs := auth.Token{
		ID: record.ID, UserID: record.UserID, Name: record.Name, Active: true, Scopes: scopes,
		ModelOverride:                  record.ModelOverride,
		ModelOverrideRules:             store.AuthModelOverrideRules(store.DecodeModelOverrideRules(record.ModelOverrideMap)),
		LogCommunication:               record.LogCommunication,
		Secret:                         record.Secret,
		ProjectID:                      record.ProjectID,
		ProjectName:                    s.resolveProjectName(ctx, record.ProjectID),
		ServerOverride:                 record.ServerOverride,
		ServerOverrideForceUnreachable: record.ServerOverrideForceUnreachable,
		LastUsedModel:                  record.LastUsedModel,
		UnknownModelRedirect:           record.UnknownModelRedirect,
		UnknownModelRedirectBlocked:    record.UnknownModelRedirectBlocked,
		UnknownModelFallback:           record.UnknownModelFallback,
		VendorAccess:                   store.DecodeVendorAccess(record.VendorProviderAccess),
		ClaudeModelAliases:             record.ClaudeModelAliases,
		ClaudeEffortCompatibility:      record.ClaudeEffortCompatibility,
		DecisionsConfidenceNormalize:   record.DecisionsConfidenceNormalize,
		SendUsageLimits:                record.SendUsageLimits,
		CodexModelSwitchPrompt:         record.CodexModelSwitchPrompt,
		DecisionsEmulation:             record.DecisionsEmulation,
	}
	if !hasGatewayUse(runAs) {
		return auth.Token{}, ErrTokenForbidden
	}
	return runAs, nil
}

// tokenDTO renders record, resolving its ProjectName (best-effort) via
// resolveProjectName — mirrors how ServiceName is resolved for a service
// token at bearer-lookup time.
func (s *Service) tokenDTO(ctx context.Context, record store.TokenRecord) TokenDTO {
	return TokenDTO{
		ID:                             record.ID,
		Name:                           record.Name,
		SecretPrefix:                   record.SecretPrefix,
		Status:                         record.Status,
		Scopes:                         parseScopes(record.Scopes),
		ExpiresAt:                      record.ExpiresAt,
		LastUsedAt:                     record.LastUsedAt,
		CreatedAt:                      record.CreatedAt,
		ModelOverride:                  record.ModelOverride,
		ModelOverrideMap:               store.DecodeModelOverrideRules(record.ModelOverrideMap),
		LogCommunication:               record.LogCommunication,
		Secret:                         record.Secret,
		IsChatSession:                  false,
		Deletable:                      true,
		ProjectID:                      record.ProjectID,
		ProjectName:                    s.resolveProjectName(ctx, record.ProjectID),
		ServerOverride:                 record.ServerOverride,
		ServerOverrideForceUnreachable: record.ServerOverrideForceUnreachable,
		LastUsedModel:                  record.LastUsedModel,
		UnknownModelRedirect:           record.UnknownModelRedirect,
		UnknownModelRedirectBlocked:    record.UnknownModelRedirectBlocked,
		UnknownModelFallback:           record.UnknownModelFallback,
		VendorAccess:                   decodeVendorAccessDTO(record.VendorProviderAccess),
		ClaudeModelAliases:             record.ClaudeModelAliases,
		ClaudeEffortCompatibility:      record.ClaudeEffortCompatibility,
		DecisionsConfidenceNormalize:   record.DecisionsConfidenceNormalize,
		DecisionsEmulation:             record.DecisionsEmulation,
		ClaudeCodeUsageDisplay:         record.ClaudeCodeUsageDisplay,
		SendUsageLimits:                record.SendUsageLimits,
		CodexModelSwitchPrompt:         record.CodexModelSwitchPrompt,
	}
}

// encodeVendorAccessDTO serializes the wire policy into the stored
// vendor_provider_access column. nil and the empty policy encode to "" (the strict
// default). An override object only counts when Enabled is set (presence AND
// enabled <=> override on), so a stored policy decodes back to what the owner
// meant; account ids are trimmed so a padded id cannot be stored un-matchable.
func encodeVendorAccessDTO(d *VendorAccessDTO) string {
	if d == nil {
		return ""
	}
	// include_groups only means something next to all (spec 5.1); anything else is
	// dropped rather than stored as a flag that does nothing.
	v := auth.VendorAccess{All: d.All, IncludeGroups: d.All && d.IncludeGroups}
	for _, e := range d.Groups {
		entry := auth.VendorAccessGroupEntry{GroupID: strings.TrimSpace(e.GroupID)}
		if e.PrefixOverride != nil && e.PrefixOverride.Enabled {
			entry.OverrideEnabled = true
			entry.OverridePrefix = strings.TrimSpace(e.PrefixOverride.Value)
		}
		v.Groups = append(v.Groups, entry)
	}
	for _, e := range d.Accounts {
		entry := auth.VendorAccessEntry{AccountID: strings.TrimSpace(e.AccountID)}
		if e.PrefixOverride != nil && e.PrefixOverride.Enabled {
			entry.OverrideEnabled = true
			// Store the value validateVendorAccess validated (it trims).
			entry.OverridePrefix = strings.TrimSpace(e.PrefixOverride.Value)
		}
		v.Accounts = append(v.Accounts, entry)
	}
	return store.EncodeVendorAccess(v)
}

// decodeVendorAccessDTO renders the stored column as the wire policy; nil for the
// strict default (blank, malformed, or empty) so the field is omitted.
func decodeVendorAccessDTO(s string) *VendorAccessDTO {
	v := store.DecodeVendorAccess(s)
	if !v.All && len(v.Accounts) == 0 && len(v.Groups) == 0 {
		return nil
	}
	return vendorAccessToDTO(v)
}

// vendorAccessToDTO renders a policy as the wire shape; Accounts is always an
// array on the wire (never null), even for all=true or an empty policy.
func vendorAccessToDTO(v auth.VendorAccess) *VendorAccessDTO {
	d := &VendorAccessDTO{All: v.All, IncludeGroups: v.All && v.IncludeGroups, Accounts: []VendorAccessEntryDTO{}}
	for _, e := range v.Groups {
		entry := VendorAccessGroupDTO{GroupID: e.GroupID}
		if e.OverrideEnabled {
			entry.PrefixOverride = &PrefixOverrideDTO{Enabled: true, Value: e.OverridePrefix}
		}
		d.Groups = append(d.Groups, entry)
	}
	for _, e := range v.Accounts {
		entry := VendorAccessEntryDTO{AccountID: e.AccountID}
		if e.OverrideEnabled {
			entry.PrefixOverride = &PrefixOverrideDTO{Enabled: true, Value: e.OverridePrefix}
		}
		d.Accounts = append(d.Accounts, entry)
	}
	return d
}

// chatSessionVendorAccessDTO renders users.chat_vendor_provider_access for the
// synthetic chat-session row. Unlike decodeVendorAccessDTO it is never nil: the
// zero policy is an explicit "no providers" choice there and must stay distinct
// from the unset default (all accounts and groups), which store.ChatSessionVendorAccess
// owns.
func chatSessionVendorAccessDTO(encoded string) *VendorAccessDTO {
	return vendorAccessToDTO(store.ChatSessionVendorAccess(encoded))
}

// userTokenPrincipal is the principal a USER token acts as: the owning user, and
// nothing the creating caller's own auth.Token happens to carry (scopes, a kind). It
// is who the routing grant is asked about when a user token's policy is validated.
func userTokenPrincipal(owner auth.Token) auth.Token {
	return auth.Token{UserID: owner.UserID}
}

// serviceTokenPrincipal is the principal a SERVICE token acts as: the service
// identity itself. It owns no vendor account and is provisioned into resource groups
// only as a service (ProvisionKindService), exactly as the resolver asks the grant
// about the token at request time.
func serviceTokenPrincipal(serviceID string) auth.Token {
	return auth.Token{Kind: store.TokenKindService, ServiceID: serviceID}
}

// validateVendorAccess checks a token's requested vendor-access policy against the
// accounts the token's PRINCIPAL can reach (VendorAccountsForRouting: its own accounts
// plus the ones shared with it through a resource group it is provisioned into): every
// account_id must be one of them (and appear once), every ENABLED override prefix
// must pass normalizeVendorAccountModelPrefix, and the effective public names --
// effective prefix + upstream model id -- must not collide across the checked
// accounts' current models. principal is the TOKEN's own identity (userTokenPrincipal,
// serviceTokenPrincipal), never the caller who happens to be saving it: an admin
// editing a token does not lend it their own reach.
//
// A nil policy and an empty list need no checks. With all=true the principal's OWN
// accounts are covered by the switch and the list is ignored for them (so an entry
// naming one is neither validated nor collision-checked, as before sharing); an entry
// naming any other account is a live opt-in to a SHARED account (all:true never
// covers one), so it is held to the same checks as under all=false.
//
// The check is ADVISORY, not the security gate: it keeps unreachable ids out of a new
// policy as an unknown own id always was, but the gate is the routing grant, which is
// re-evaluated live on every request -- a policy that names an account that stops
// being reachable (a downgrade, a pause, a removed provision) simply routes nothing.
// A collision that only emerges later (a vendor ships a new model after save) is
// caught by the routing backstop, so a per-account models-read failure is logged and
// skipped rather than failing the save; a failure to read the principal's own accounts
// at all is an infrastructure error and is returned raw (a 500, not the 400 reserved
// for ErrTokenVendorAccessInvalid / ErrTokenVendorAccessConflict). The shared arm of
// the grant fails CLOSED (VendorAccountsForRouting), so a store error there reads as
// "not reachable" -- the same answer routing gives in that window.
func (s *Service) validateVendorAccess(ctx context.Context, principal auth.Token, d *VendorAccessDTO) error {
	includesGroups := d != nil && (len(d.Groups) > 0 || d.IncludeGroups)
	if includesGroups && principal.IsService() {
		return fmt.Errorf("%w: a service owns no vendor account group", ErrTokenVendorAccessInvalid)
	}
	if d == nil || (len(d.Accounts) == 0 && len(d.Groups) == 0 && !(d.All && d.IncludeGroups)) {
		return nil
	}
	if s.routes == nil {
		if d.All && len(d.Groups) == 0 {
			return nil
		}
		return fmt.Errorf("%w: vendor accounts unavailable", ErrTokenVendorAccessInvalid)
	}
	byID, err := s.reachableVendorAccountsByID(ctx, principal)
	if err != nil {
		return err
	}
	check := vendorAccessCheck{
		byID:         byID,
		seen:         make(map[string]struct{}, len(d.Accounts)),
		names:        make(map[string]string),
		groupMembers: make(map[string]map[string]struct{}),
		groupNames:   make(map[string]string),
	}
	// Groups first: an account entry that names one of a group's members must know
	// the group's members to tell "shadowed by the group" from a real clash.
	if err := s.claimVendorAccessGroups(ctx, principal, byID, d, &check); err != nil {
		return err
	}
	for _, e := range d.Accounts {
		if d.All && coveredByAll(principal, byID, e) {
			continue
		}
		if err := s.checkVendorAccessEntry(ctx, &check, e); err != nil {
			return err
		}
	}
	if d.All {
		return s.checkOwnAccountsAgainstGroups(ctx, principal, &check)
	}
	return nil
}

// coveredByAll reports whether policy entry e names one of principal's OWN accounts,
// the only kind an all=true policy covers (and so ignores the entry for).
func coveredByAll(principal auth.Token, byID map[string]routing.VendorAccount, e VendorAccessEntryDTO) bool {
	acc, ok := byID[strings.TrimSpace(e.AccountID)]
	return ok && routing.TokenOwnsVendorAccount(principal, acc)
}

// vendorAccessCheck is the working state of one validateVendorAccess run.
type vendorAccessCheck struct {
	byID  map[string]routing.VendorAccount // the accounts the principal can reach, by id
	seen  map[string]struct{}              // account ids already listed in the policy
	names map[string]string                // effective public name -> id of the account or group that first produced it
	// groupMembers lists, per opted-in group id, every member account of the group
	// (usable or not): a clash between a group and one of these is the group
	// shadowing its member, not a conflict (spec 5.1).
	groupMembers map[string]map[string]struct{}
	// groupNames is the public name -> group id of every name an opted-in group
	// claims, and subscriptionsOn the vendor_subscriptions_enabled switch the group
	// claims were computed under (checkOwnAccountsAgainstGroups reuses it).
	groupNames      map[string]string
	subscriptionsOn bool
}

// shadows reports whether group id groupID has accountID as a member.
func (c *vendorAccessCheck) shadows(groupID, accountID string) bool {
	_, ok := c.groupMembers[groupID][accountID]
	return ok
}

// claim records source (an account id, or a group id) as the producer of the public
// name and reports ErrTokenVendorAccessConflict when another source already produced
// it, except for a group and one of its own members (the group wins the name).
func (c *vendorAccessCheck) claim(name, source string) error {
	prior, clash := c.names[name]
	switch {
	case !clash || prior == source:
		c.names[name] = source
	case c.shadows(prior, source):
		// the earlier group shadows this member; the name stays the group's
	case c.shadows(source, prior):
		c.names[name] = source
	default:
		return fmt.Errorf("%w: %q is served by both %q and %q", ErrTokenVendorAccessConflict, name, prior, source)
	}
	return nil
}

// reachableVendorAccountsByID loads the accounts principal can reach keyed by id:
// the routing grant, own accounts and the accounts shared with it, which is the very
// set the resolver enumerates for it. A read failure of its own accounts is an
// infrastructure error and is returned raw, so the endpoints answer 500 rather than
// a 400 the client cannot act on.
func (s *Service) reachableVendorAccountsByID(ctx context.Context, principal auth.Token) (map[string]routing.VendorAccount, error) {
	accounts, err := s.VendorAccountsForRouting(ctx, principal)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]routing.VendorAccount, len(accounts))
	for _, a := range accounts {
		byID[a.ID] = a
	}
	return byID, nil
}

// checkVendorAccessEntry validates one policy entry in order -- the account is
// reachable by the principal (its own, or shared with it), is listed once, carries a
// valid override prefix, and its effective public names do not collide with those
// already claimed by earlier entries -- so the first failure is the one reported. An
// id the principal cannot reach is "unknown", the same answer for a missing account
// and a foreign one (no existence leak). An unreadable model list skips the collision
// check for that account only (logged; the routing backstop still applies).
func (s *Service) checkVendorAccessEntry(ctx context.Context, check *vendorAccessCheck, e VendorAccessEntryDTO) error {
	id := strings.TrimSpace(e.AccountID)
	acc, ok := check.byID[id]
	if !ok {
		return fmt.Errorf("%w: unknown account %q", ErrTokenVendorAccessInvalid, id)
	}
	if _, dup := check.seen[id]; dup {
		return fmt.Errorf("%w: account %q listed more than once", ErrTokenVendorAccessInvalid, id)
	}
	check.seen[id] = struct{}{}
	prefix, err := tokenVendorEntryPrefix(acc, e)
	if err != nil {
		return err
	}
	models, err := s.routes.VendorAccountModels(ctx, acc.ID)
	if err != nil {
		slog.Warn("portal: token vendor-access collision check skipped for an account whose models could not be read; the routing backstop still applies",
			"account_id", acc.ID, "error", err)
		return nil
	}
	return check.claimNames(id, prefix, models)
}

// tokenVendorEntryPrefix resolves the prefix an entry serves its account's models
// under: the account's own model_prefix, or -- when the entry carries an ENABLED
// override -- the normalized (trimmed, charset-checked) override value.
func tokenVendorEntryPrefix(acc routing.VendorAccount, e VendorAccessEntryDTO) (string, error) {
	if e.PrefixOverride == nil || !e.PrefixOverride.Enabled {
		return acc.ModelPrefix, nil
	}
	norm, err := normalizeVendorAccountModelPrefix(e.PrefixOverride.Value)
	if err != nil {
		return "", fmt.Errorf("%w: account %q: %w", ErrTokenVendorAccessInvalid, acc.ID, err)
	}
	return norm, nil
}

// claimNames records the effective public name (prefix + upstream model id) of each
// of sourceID's models, and reports ErrTokenVendorAccessConflict when another source
// already produced one of them (see claim).
func (c *vendorAccessCheck) claimNames(sourceID, prefix string, models []routing.VendorAccountModel) error {
	for _, m := range models {
		if err := c.claim(prefix+m.UpstreamModel, sourceID); err != nil {
			return err
		}
	}
	return nil
}

// resolveProjectName returns projectID's display name, or "" when projectID
// is empty, the project no longer exists, or no ProjectStore is wired
// (best-effort — a stale/unresolvable project id never fails the caller, it
// just yields an empty display name; mirrors the ServiceName resolution at
// bearer-lookup time in SQLiteStore.LookupBearer).
func (s *Service) resolveProjectName(ctx context.Context, projectID string) string {
	if projectID == "" || s.projects == nil {
		return ""
	}
	p, err := s.projects.ProjectByID(ctx, projectID)
	if err != nil {
		return ""
	}
	return p.Name
}

// assignTokenProject resolves and membership-checks a token's desired project
// attribution (spec §4/§6, Task 5). An empty projectID always clears the
// attribution (no check needed — a token owner may always detach). A
// non-empty projectID must both EXIST (else ErrProjectNotFound) and have
// ownerUserID as a member of it per §4 — owner, direct project_members row,
// or a group assigned to the project (else ErrProjectNotMember) — enforced
// here so the frontend picker is advisory, not the security boundary; a raw
// API call cannot attribute a token to a project its owner cannot see.
func (s *Service) assignTokenProject(ctx context.Context, ownerUserID, projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", nil
	}
	if _, err := s.projects.ProjectByID(ctx, projectID); err != nil {
		return "", ErrProjectNotFound
	}
	member, err := s.isProjectMember(ctx, ownerUserID, projectID)
	if err != nil {
		return "", err
	}
	if !member {
		return "", ErrProjectNotMember
	}
	return projectID, nil
}

func sortTokenRecords(records []store.TokenRecord) {
	sort.Slice(records, func(i, j int) bool {
		if records[i].CreatedAt.Equal(records[j].CreatedAt) {
			return records[i].ID > records[j].ID
		}
		return records[i].CreatedAt.After(records[j].CreatedAt)
	})
}

func parseScopes(raw string) []string {
	var scopes []string
	if err := json.Unmarshal([]byte(raw), &scopes); err != nil {
		return []string{}
	}
	return scopes
}

func percentile95(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	index := (len(values)*95 + 99) / 100
	if index < 1 {
		index = 1
	}
	return values[index-1]
}

// claudeCodeTokenSecretPrefix is `{"alg":"none","typ":"JWT"}` and
// `{"aud":"claude-gateway"}`, each base64url-encoded, plus the separating dot.
// Claude Code shows an Anthropic subscription's usage limits only when its
// bearer token is a JWT whose payload `aud` is `claude-gateway`; it decodes the
// payload without verifying anything. The gateway never parses or verifies this
// shape either: the whole string is an opaque bearer that is only SHA-256
// hashed, and the opaigw_ secret after the last dot is what carries the
// entropy.
const claudeCodeTokenSecretPrefix = "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0.eyJhdWQiOiJjbGF1ZGUtZ2F0ZXdheSJ9."

// claudeCodeTokenSecret gives a freshly generated secret the Claude Code shape.
func claudeCodeTokenSecret(secret string) string {
	return claudeCodeTokenSecretPrefix + secret
}

func generateSecret() (string, error) {
	value, err := compactRandomHexWithError(32)
	if err != nil {
		return "", err
	}
	return "opaigw_" + value, nil
}

func compactRandomHex(length int) string {
	value, err := compactRandomHexWithError(length)
	if err != nil {
		return "fallback"
	}
	return value
}

func compactRandomHexWithError(length int) (string, error) {
	buf := make([]byte, length)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func secretPrefix(secret string) string {
	if len(secret) <= 8 {
		return secret
	}
	return secret[:8]
}

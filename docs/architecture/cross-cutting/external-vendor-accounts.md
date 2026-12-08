<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 OnPrem AI Gateway contributors -->

# External Vendor Accounts ("Anbieter")

A portal user can connect an **external AI vendor account** — a plain platform
API key, or a consumer **subscription** reached through the vendor's own OAuth
login — and route their own requests through it, alongside the self-hosted AI
servers. The portal menu label is **"Anbieter"** (de) / **"Providers"** (en); in
code, the wire and the schema the entity is a `vendor_account`, deliberately
named apart from the heavily overloaded **"provider"** adapter term
([ADR-049](../09-architecture-decisions.md#adr-049--vendor-accounts-are-a-first-class-entity-the-subscription-oauth-path-is-experimental-and-tos-restricted),
[Glossary](../12-glossary.md)).

Two bespoke vendors ship: **OpenAI** and **Anthropic**. Each is reachable through
either of two auth types — a documented, metered **API key**, or an
**experimental, ToS-restricted subscription** path. The subscription path reuses
consumer OAuth tokens through a third-party gateway, which is against both vendors'
consumer Terms and is reverse-engineered throughout; it is **off by default**,
behind a master feature flag, and every reverse-engineered constant is marked
**VERIFY-LIVE** (§10).

Five further vendors are **OpenAI-compatible hosted providers**: **x.ai** (Grok),
**OpenRouter**, the **Kilo Gateway**, **Google Gemini** (through Google's
OpenAI-compatible shim) and a **Custom** endpoint the user addresses themselves.
They speak OpenAI `chat/completions` with a Bearer key, so they are **api-key
only** presets over the one OpenAI client, driven by a data registry and a stored
`base_url` rather than by bespoke code (§4.4,
[ADR-052](../09-architecture-decisions.md#adr-052--openai-compatible-vendors-are-presets-over-one-openai-client-a-stored-root-url-plus-a-registry-derived-path-prefix)).

One more vendor reaches Google Gemini through its **own** wire instead of the
OpenAI shim: **Google Gemini (native)**, vendor id `google_native`. It is a preset
too (api-key only, a stored root, the same registry), but its `Dialect` selects a
dedicated provider kind and client that speak `generateContent` and authenticate
with `x-goog-api-key` (§4.5,
[ADR-054](../09-architecture-decisions.md#adr-054--native-google-gemini-dialect-its-own-vendor-id-and-provider-kind-selected-by-the-preset-dialect-field-over-a-leaf-translation-package)).
It is a separate account from the shim `google` one, so both can exist side by side.

The feature reuses the gateway's existing credential sealing, routing `Target`,
dispatch and usage machinery wherever possible. The genuinely new parts are a
first-class account entity (§1), an OAuth subsystem — connect + token refresh —
(`internal/vendorauth`, §3), model-independent credential validation that
tells a rejected login from a wrong model (§3.5), a small native Anthropic
Messages client, an OpenAI Responses translate client and a native Gemini
`generateContent` client (`internal/provider`, §4), two static dispatch extensions (extra headers + a system-prompt masquerade,
§4), a usage/limits snapshot fed by the vendor's rate-limit response headers and,
for an OpenAI subscription and for an OpenRouter or Kilo api key, an active usage
pull with its own refresh endpoint (§5),
and a discovery of each account's real model catalog from the vendor, served under
an optional per-account prefix (§6). An account is **personal** by default, and its
owner, if an admin, may **share** it through the management-group and
resource-group machinery AI servers use, at a tiered share level (§1.1), with a
routing eligibility that is a **pure grant** and deliberately not the server rule
(§4.6); who may do what to a shared account is authorization by level (§8). Which of
the accounts a principal can reach each API token may use is the token's own,
strictly opt-in decision, per account and always by name for a shared one, with an
optional per-token prefix override (§11,
[ADR-060](../09-architecture-decisions.md#adr-060--shared-vendor-accounts-a-tiered-share-level-a-pure-routing-grant-authorization-by-level-and-a-per-account-opt-in)).
Several accounts of one vendor can be put into a personal, ordered **vendor account
group** that serves a request from the first member with room and moves on when a member is
almost used up or the vendor answers a limit error (§12, [ADR-112](../09-architecture-decisions.md#adr-112--vendor-account-groups-are-personal-ordered-same-vendor-sets-that-shadow-their-members-fail-over-per-account-and-model-on-status-only-limit-errors-and-skip-thresholds-for-members-whose-usage-is-not-shared)).

## 1. The entity and its ownership

A `vendor_account` is owned by exactly one user and is **personal** by default
(`share_level = none`): usable only for that user's own requests, the owner's
interactive portal session (which follows the owner's stored chat-session policy, by default
all of the owner's own accounts) and the owner's own API tokens **that have been opted in
to it** (§11; a token reaches no account until the owner grants it). The owner, if an
admin, may **share** it (§1.1): it is then also usable by the principals, users and
services, provisioned into a resource group that contains it, and manageable by the
co-managers of the management groups it is assigned to, at the share level's reach.
Sharing is the second phase of ADR-049, built as that ADR shaped it (a link table plus
a resolver filter extension, not a rewrite), and sits behind its own default-off
master switch (§7).

| Field | Meaning |
|---|---|
| `id` | `va_`-prefixed, random hex. |
| `owner_user_id` | FK → `users(id)` `on delete cascade`. The single owner, by design (§1.3): the one principal a personal account serves, and the only one who can raise it. |
| `vendor` | `openai` \| `anthropic` (`routing.VendorOpenAI` / `VendorAnthropic`) \| `xai` \| `openrouter` \| `kilo` \| `google` \| `google_native` \| `openai_compatible` (`routing.VendorXAI` / `VendorOpenRouter` / `VendorKilo` / `VendorGoogle` / `VendorGoogleNative` / `VendorOpenAICompatible`; the last is the Custom endpoint). The six newer ids are the **preset** vendors (`routing.IsPresetVendor`): five are the OpenAI-compatible vendors (§4.4; `routing.IsOpenAICompatibleVendor`, a preset whose `Dialect` is empty), and `google_native` is the native Gemini one (§4.5; `routing.IsNativeGeminiVendor`, `Dialect == "gemini"`), distinct from the shim `google`. Immutable after creation. |
| `auth_type` | `api_key` \| `subscription` (`routing.VendorAuthAPIKey` / `VendorAuthSubscription`). Immutable after creation. |
| `name` | User-facing label. |
| `status` | `active` \| `disabled` \| `needs_reconnect`. The last is system-managed (§3.4): a refresh rejection flips an account to it; the operator cannot set it directly. |
| `api_key` | **Sealed** (`enc:`/`plain:`), populated only when `auth_type = api_key`. |
| `oauth_tokens` | **Sealed** JSON token set, populated only when `auth_type = subscription`. |
| `model_prefix` | Optional per-account namespace for the account's model ids (migration 83; `''` = none). The service trims it and accepts at most 64 bytes from `A-Z a-z 0-9 - _ . ~ : / @ +` (the URL-path-safe characters of a model id) with no `..`, anything else being `400 vendor_account.model_prefix_invalid`. It is **applied**, not merely stored: every model the account serves is advertised and requested as the prefix plus the vendor's own id, while the vendor is still sent the bare id (§6.5). The DTO reports it and the create/update requests accept it. |
| `share_level` | `none` \| `shared` \| `full` (`routing.VendorShareLevelNone` / `VendorShareLevelShared` / `VendorShareLevelFull`; migration 91, `text not null default 'none'`, so every account that predates sharing is personal with no data step). Changed only by the share-level lifecycle (§1.3), never by the full-row update or the create, which both leave it at its column default. A level the service does not recognise reads as `none`, fail closed. See §1.1. |
| `system_group_id` | The **containment root** of a shared account (migration 91; opaque, no foreign key like `ai_servers.system_group_id`; `''` until the account is first raised): the one system group its management groups and its linked resource groups must sit under (§1.2). |
| `base_url` | The upstream **root** URL of a preset account, OpenAI-compatible or native Gemini (migration 86; `''` for the bespoke `openai` / `anthropic` accounts, whose hosts are fixed). Stored as a root **without** `/v1` or any other path prefix: the client appends the preset's prefix and the resource (`{prefix}/chat/completions`, `{prefix}/models`; §4.4), or, for native Gemini, its own `/v1beta/models/{model}:generateContent` (§4.5). Defaulted from the preset at create (required for `openai_compatible`), https only with no userinfo, query or fragment, and **immutable** after creation: it is absent from the update request. The DTO always carries it. |

At most one of `api_key` / `oauth_tokens` is populated per row — a subscription
account created but not yet connected, and an api-key account with no key set, have
neither (the exclusivity is enforced in the
service, not the schema). A per-account model catalog
(`vendor_account_models`) and a rate-limit usage snapshot (`vendor_account_usage`)
hang off the account, both `on delete cascade`. Each catalog row pairs the id a
client requests (`gateway_model`, the prefix plus the vendor's id) with the id
the vendor is sent (`upstream_model`), the API flavor, and the vendor's
human-readable `display_name` (`''` when it gave none; since migration 83). The
catalog starts as a small **static guess** keyed by vendor **and** auth type
(§10), written when the account is created (empty for the preset vendors, which
have no seed and are filled by discovery alone), and is **replaced
by the vendor's real list** once discovery has run (§6). The three tables and the
`usage_events.account_id` attribution column are migration 82; migration 84 later
adds the spend-control columns to the usage snapshot (§5.2), and migration 86 the
immutable `base_url` of a preset account (OpenAI-compatible or native Gemini);
migrations 90 to 92 add the share model (§1.1): the sixth co-manager flag, the
`share_level` and `system_group_id` columns with the `vendor_account_admin_groups`
table, and the `resource_group_vendor_accounts` link table; see
[Data Model](../reference/data-model.md#external-vendor-accounts-anbieter).

The domain type is `routing.VendorAccount`, stored across all three drivers
(memory / SQLite / PostgreSQL) through the usual `routing.Store` composition; the
portal view is `portal.VendorAccountDTO`, which carries **no** credential material
— the sealed key and token set are reduced to the `api_key_set` /
`subscription_connected` booleans ([Secrets at rest](#9-secrets-at-rest)), whoever
the viewer is. It is rendered **for the viewer** and gains the share fields
(`share_level`, `admin_groups`, `system_group_id` / `system_group_name`, `is_owner`,
`shared_by`); a **member** of a shared account gets a separate, minimal allowlist
view (§8.2).

### 1.1 Share levels

`vendor_accounts.share_level` is an enum, not a boolean: three named states read
better than two flags, and the level decides how much a co-manager (CM) may do
(§8). It is `text`, like the table's other free-text enums (`auth_type`, `status`).

| Level | Meaning |
|---|---|
| `none` | A **personal** account: the default, and what every account is until its owner raises it. Never in anyone else's pool. A management-group or resource-group link that somehow survives at `none` grants nothing, because every gate and listing reads the level live. |
| `shared` | The account enters the server-like model: it is assigned to management groups and linked into resource groups. A CM may **operate** it (status, model prefix, rename, test connection, model refresh, usage refresh); the credential, the management-group and resource-group assignment, the delete and the lowering stay owner-only. A principal provisioned into a linked resource group may route to it once its token opts in (§4.6, §11). |
| `full` | **Complete owner-equivalent delegation**: a CM may do everything the owner can, the credential, the group and resource-group assignment, the delete and the lowering, except **raise** the level. The owner's control is structural (they own the record and chose the level, and can always lower it) and not an operation reserved at `full`. A subscription account can never be `full` (§10). |

The full authorization matrix is §8.1. With the sharing master switch off (§7) the
**effective** level of every account is `none`: a pause, not an un-share.

### 1.2 Management groups, the containment root and resource-group links

Management and assignment **mirror AI servers**, with the vendor-account twin of each
piece, and routing eligibility does **not** (§4.6):

- **Management groups** (`vendor_account_admin_groups`, at least one while the account
  is shared): the admin-tier groups whose owners and co-managers manage the account. A
  CM is an owner or co-manager of one of them who holds the sixth co-manager
  permission `can_manage_vendor_accounts` (migration 90, a one-line wrapper
  `vendorAccountManageGroupIDs` over the predicate its five siblings use; default
  `true`, so no existing co-manager is narrowed).
- **The containment root** (`system_group_id`): like a server, a shared account's
  management groups share one parent system group, which becomes its root. It is set at
  the first raise from `none` and is **immutable while the account stays shared or
  full**; only a downgrade to `none` clears it. An account and a resource group link
  only when their roots match (`vendorAccountRootMatches` fails closed on an empty
  root). The edge: an FK cascade may delete the last `vendor_account_admin_groups` row
  while the account stays shared with a non-empty root. The account then has zero
  management groups, remains owner-manageable and lowerable, and re-adding a
  management group must match the retained root (or a downgrade to `none` resets it).
- **Resource-group links** (`resource_group_vendor_accounts`): the groups whose
  provisioned principals can route to the account. There are two paths that write the
  same single row, mirroring `resource_group_servers`: the **owner's self-service**
  (join and leave a group the owner is a member of an admin group of, at `shared` or
  `full`, on `.../vendor-accounts/{id}/resource-groups`) and the **resource-group
  manager's side** (a manager with `can_manage_resources` adds an account to the group
  on `PUT /resource-groups/{id}/vendor-accounts`, additionally needing to operate the
  account, the account to be `full`, and the roots to match; removal needs only the
  group). A link makes an account **offerable**; it never makes it **usable** by
  itself (§4.6).

### 1.3 Raise, lower and the owner-delete consequence

- **Raise** (`none` to `shared` to `full`): the **owner**, who must be an admin right
  now (the token carries the admin scope **and** the user's current role is `admin` or
  `system_admin`), on an owned account, carrying **at least one** management group
  (which establishes the root). A subscription account may be raised to `shared` only
  and only while `vendor_subscription_sharing_enabled` is on (§10). The writes are
  ordered **root, then groups, then the level last**, so every failure leaves the
  account private or unchanged and never half-shared: until the level moves, every gate
  and listing reads the account as `none`, so a link or a root left behind by a failed
  raise grants nothing and is overwritten by the retry.
- **Lower**: the **credential gate's** shape: the owner at every level (ownership alone,
  so an owner can un-share even after losing the admin role) and a CM at `full` only. It
  never looks at the subscription flag: an account can always be un-shared. Lowering to
  `none` is `ClearVendorAccountSharing`, **one transaction** that sets the level to
  `none` **first**, then deletes every management-group link and every resource-group
  link, then clears the root, so even a torn write leaves the account owner-only. It
  always runs, even for an account that already reads `none`, so it is idempotent and
  also scrubs a leftover link. `full` to `shared` changes only the level (the groups,
  the root and the links stay). A downgrade takes effect on the next resolve, because
  the grant re-reads the live level (§4.6).
- **Usage opt-in** (`PUT /api/portal/vendor-accounts/{id}/share-usage`, `{enabled}`,
  `SetVendorAccountShareUsage`): the **owner's** decision to show the account's usage
  figures to everyone allowed to use it (column `share_usage_with_members`, migration
  110; the column default stays off, but the create path switches it **on for every account
  created from the vendor-account-groups change on**: `share_usage_with_members` on
  `POST /api/portal/vendor-accounts` is optional and a missing value means `true`, and the
  create form shows the toggle ticked. Accounts that existed before keep their stored value,
  because a stored off cannot be told from a deliberate choice, so no data step flips them).
  The owner check of the raise gate without the admin role (a CM or
  a member is `403`, a stranger, an unknown id and system scope `404`); behind the
  `vendor_accounts_enabled` flag but **not** gated on the sharing flags and allowed at
  any level (it grants nothing while the account is private). It unlocks the figures in
  the member view (§8.2) and the rate-limit response headers of Claude Code (§4.1, *Anthropic subscription Messages passthrough*) and Codex (compatibility-and-inference §9.5, ADR-108), and then only on a token that has `send_usage_limits` (ADR-110): the entitlement decides who may see the figures, the token switch whether its client is sent them.
- **Memory-store cascades.** Deleting an account drops its management-group links by a
  single-key delete and its resource-group links by a **reverse-direction loop over
  every group** (the map is keyed group to account, like `resource_group_servers`); a
  resource-group delete drops its own entry; the conformance suite asserts both on all
  three drivers. As with `server_admin_groups`, a user-group delete cascades
  `vendor_account_admin_groups` on the SQL drivers only and leaves a dangling entry in
  memory mode, which is harmless because routing is keyed on the resource-group link and
  the live level, never on management-group membership.
- **The owner-delete consequence.** `vendor_accounts.owner_user_id` stays
  `not null … on delete cascade`, a single owner, so deleting the owning user's row
  hard-deletes every account they own, including a `full`, org-shared one, and revokes
  every borrower, with **no ownership-transfer path** (servers use the many-to-many
  `server_owners` to survive one owner's removal; a credential deliberately has exactly
  one owner). The portal has no user-delete operation today (a user is disabled, not
  deleted), so this is a property of the schema that a direct database delete or a
  future feature would trigger, and the owner's own account delete does the same on
  purpose. An ownership-transfer operation is a named follow-up
  ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

## 2. The two auth types

The two types below apply to the bespoke `openai` and `anthropic` vendors. **The
five OpenAI-compatible vendors (x.ai, OpenRouter, Kilo, Google, Custom) are
`api_key` only**, and so is native Gemini (`google_native`): they have no OAuth,
no connect flow and no subscription backend, and creating one with
`auth_type = subscription` is refused with `400 vendor_account.auth_type_invalid`
(§4.4, §4.5).

**`api_key`.** The user pastes a platform API key (`sk-…` / `sk-ant-…`). Cheap,
documented, stable, and legal — it is the user's own metered key. The gateway
seals it at rest and sends it as the vendor's own API-key header at dispatch
(§4). This is the recommended path.

**`subscription`.** The user connects a consumer subscription (Claude Pro/Max,
ChatGPT/Codex Plus/Pro/Team) through the vendor's OAuth login, and inference is
served against the vendor's **subscription backend** rather than its metered API.
Reverse-engineered, undocumented, and restricted by both vendors' consumer Terms
(§10). A subscription account is created **unconnected**; a connect flow (§3) fills
its sealed OAuth token set afterwards.

The `subscription` type is also **independently switchable**. The
`vendor_subscriptions_enabled` system setting (default **on**, §7), distinct from the
`vendor_accounts_enabled` module flag, gates this auth type and nothing else: while it
is off a subscription account cannot be created or connected, and an existing one is
kept but neither routed nor listed, whereas an `api_key` account is never affected. An
operator can therefore keep the documented API-key path and shut the experimental,
ToS-restricted one off without turning the whole module off. (It is an
operator-wide switch and has nothing to do with account sharing, which has its own
switches, §7.)

## 3. Connect flows (`internal/vendorauth`)

All vendor OAuth constants — client ids, authorize/token URLs, redirect URIs,
scopes, beta headers, device-code endpoints, token-claim names — live in **one
file**, `internal/vendorauth/constants.go`, every value marked
reverse-engineered and VERIFY-LIVE. The flow functions read them through an
overridable `Endpoints` struct, so a live operator (or a unit test against an
`httptest` server) can point them at a corrected endpoint without touching the
flow code. `vendorauth` may import `capture` (for sealing) and nothing from
`provider`, `portal` or `routing`.

Three connect methods exist. All run the **credential gate** (§8: the owner, or a CM
of a `full` account; a subscription account is shared at most at `shared`, so in
practice the owner) and are gated in `portal.Service` by the
`vendor_accounts_enabled` master flag and, as the last check, the
`vendor_subscriptions_enabled` switch (a refused connect is
`409 vendor_accounts.subscriptions_disabled`, §7), and a successful
connect (by any method) sets the account's status to `active`, clearing a prior
`needs_reconnect`, and then runs a best-effort **model discovery** (§6.2) so the
account serves the models its vendor really offers rather than the static guess;
that discovery can never fail a connect. The HTTP endpoints are
under `POST /api/portal/vendor-accounts/{id}/connect/*`
([API Surface](../reference/api-surface.md#vendor-accounts-anbieter)).

### 3.1 Token import (both vendors) — the quick start

The user supplies OAuth tokens they already hold (`POST .../connect/import` with
`{access_token, refresh_token?, expires_at?}`). A store that cannot seal the
token set (a disk-backed store without an encryption key) is refused first with
`400 vendor_account.connect_key_required`, before the token is sent anywhere.
Before anything is stored, the access token is checked once against the vendor (§3.5): a token the vendor
definitively rejects is refused with `400 vendor_account.connect_invalid_credentials`
and nothing is persisted, while an unreachable vendor or an inconclusive answer
still lets the import through. The backend then seals the tokens into
`oauth_tokens` and marks the account connected.

Two details are filled in so that an import yields the same token set the
code-paste flow does:

- **Identity (OpenAI).** The ChatGPT account id and plan type are read,
  best-effort, from the access token's JWT claims (the `https://api.openai.com/auth`
  namespace); when the token carries no account id, it is backfilled from the
  validation answer (§3.5).
- **Expiry.** A pasted token has no `expires_in`. When the request carries no
  `expires_at`, the expiry is read from the access token's JWT `exp` claim (an
  OpenAI token is a JWT; an Anthropic one is opaque and yields none, which is why
  the file-assisted import below sends the explicit `expiresAt` that a Claude Code
  credential file carries). Without a known expiry the lazy refresh (§3.4) never
  fires for the token, so an import with no known expiry would keep presenting a
  lapsed access token for good, even when a refresh token was supplied that could
  have renewed it.

The portal ships a guide for finding the tokens: Claude Code's
`~/.claude/.credentials.json` (or the macOS Keychain entry, or `claude setup-token`)
and Codex's `~/.codex/auth.json`.

**File-assisted import.** Picking the right field out of those files by hand is
error-prone; the usual slip is pasting Codex's `id_token`, which is an identity
token the gateway cannot use, where the `access_token` belongs. The import panel
therefore also accepts the file itself. It is read and parsed **in the browser**
(`parseCredentialFile`, a pure module with no network access): the size is capped
at 1 MiB before the file is read, the vendor is recognized from the file's content
(the file name only breaks a tie), and a file for the other vendor than the
account is refused locally. Only `{access_token, refresh_token, expires_at}` are
then submitted through the *same* import endpoint as a manual paste, so both
ways get the same validation and no server code path accepts a credential file.
This is data minimization: the raw file, its `id_token`, a sibling
`OPENAI_API_KEY` and every other field **never leave the browser**. The parser's
failures are fixed strings keyed by a code that the UI localizes; none quotes the
file, because a JSON syntax-error message would echo a fragment of a credential.
An `id_token`-only file is rejected with an explanation instead of being sent and
left to surface later as a 401.

### 3.2 Authorization-code paste (both vendors)

Suited to a remote gateway, since no OAuth callback reaches the server.
`POST .../connect/begin` generates a PKCE verifier + `state`, stores them in an
in-memory pending map keyed to the account, and returns the vendor authorize URL
(`{authorize_url}`). The portal opens it; the user signs in and approves, the
vendor shows a `code#state` string (Anthropic) or lands the browser on a dead
loopback URL carrying the code (OpenAI), and the user pastes it back to
`POST .../connect/complete` with `{code}` (a bare code, `code#state`, or a whole
callback URL is accepted). The backend verifies the state, exchanges the code
with the PKCE verifier at the vendor token endpoint, and seals the resulting
token set.

Anthropic exchanges at its console token URL with a JSON body;
OpenAI uses form-encoded bodies at its OAuth token URL. The `state` is verified
when the pasted value carries it; PKCE binds the exchange either way.

### 3.3 Device-code (OpenAI only)

OpenAI additionally offers the Codex CLI's **bespoke `deviceauth` protocol**
(not RFC 8628), which works for both local and remote gateways because it is
poll-based and needs no callback. `POST .../connect/device/begin` requests a user
code and returns `{user_code, verification_url}` for the UI to display;
`POST .../connect/device/poll` is called on an interval and answers
`{connected: bool}` — `false` while the user has not approved yet, `true` once the
account is connected (no token is ever returned). A poll that meets a transient
upstream error (5xx/429/network) keeps the pending entry alive and keeps polling;
only a 4xx rejection or the pending-state expiry ends it. Anthropic has no device
flow. Device-code is one of OpenAI's three connect methods — the portal offers
code-paste, device-code and token import — not a required or primary one.

### 3.4 Token refresh

The subscription bearer is resolved and, when stale, refreshed **lazily at
dispatch** (`subscriptionAuthCtx` / `resolveSubscriptionBearer`,
`internal/gateway/server.go`). If the sealed access token is within a small buffer
(`vendorTokenRefreshBuffer`, 2 minutes) of its expiry, the gateway refreshes with
`grant_type=refresh_token`, re-seals the token set in place through a **narrow
writer** (`SetVendorAccountOAuthTokens`, which writes only `oauth_tokens` and
`updated_at`, so a refresh cannot clobber a concurrent rename or status change),
and persists it. The whole sequence runs under a
**per-account lock** (`lockVendorAccount`) so concurrent dispatches for one
account single-flight the refresh instead of each burning the refresh token. The
explicit model refresh (§6.3) asks for a refresh through this same path and lock
rather than refreshing by itself. The portal PATCH does not clobber it either: an
operate-only PATCH (`name`, `status`, `model_prefix`) writes only those columns and
`updated_at` through `UpdateVendorAccountOperateFields`, never `oauth_tokens`. Only a
PATCH that carries the api key (the credential gate) still rewrites the whole row from
a copy it loaded earlier and outside both locks, so a subscription account's
`api_key: ""` clear can write the superseded single-use refresh token back — a known,
narrowed, tracked limitation (§10). The
refresh is **vendor-aware**: an Anthropic token goes only to the Anthropic token
endpoint and an OpenAI token only to the OpenAI one; the `resolveSubscriptionBearer`
switch is fail-closed, serving no bearer for an unrecognized vendor.

The whole path is **fail-open**: on any failure the request proceeds **without**
a bearer (and the upstream answers 401/403) rather than faulting. A refresh
**rejection** (a revoked/expired refresh token) additionally flips the account to
`needs_reconnect`, which the portal surfaces. A 401 on an unexpired-but-revoked
access token does **not** flip the status (it is bounded by the token TTL) — a
known limitation recorded in §10.

### 3.5 Credential validation

A failed chat conflates two unrelated problems — a login the vendor rejects and a
model the backend does not serve — and the seeded model ids are a best guess
(§10). Validation separates them. Four fixed-URL probes in
`internal/vendorauth/validate.go`, plus two that take their URL as an argument
(the OpenAI-compatible vendors and native Gemini, below), each make **one cheap GET that names no
model**, so an authentication verdict can never be mistaken for a wrong-model
error. The fixed URLs live in `constants.go` beside the OAuth constants. The
native Gemini probe (`ValidateGeminiAPIKey`, below) takes its URL as an argument
too, and sends the key in `x-goog-api-key` instead of a Bearer header.

| Credential | Probe | Auth headers | Provenance |
|---|---|---|---|
| OpenAI **subscription** access token | `GET https://chatgpt.com/backend-api/wham/accounts/check` | `Authorization: Bearer` | reverse-engineered, **VERIFY-LIVE** |
| Anthropic **subscription** access token | `GET https://api.anthropic.com/api/oauth/profile` | `Authorization: Bearer`, `anthropic-beta: oauth-2025-04-20`, `anthropic-version` | reverse-engineered, **VERIFY-LIVE** |
| OpenAI **`api_key`** | `GET https://api.openai.com/v1/models` | `Authorization: Bearer` | documented public API |
| Anthropic **`api_key`** | `GET https://api.anthropic.com/v1/models` | `x-api-key`, `anthropic-version` | documented public API |
| x.ai, Google, Custom **`api_key`** | `GET {base}{prefix}/models` (`https://api.x.ai/v1/models`, `https://generativelanguage.googleapis.com/v1beta/openai/models`, the user's root plus `/v1/models`) | `Authorization: Bearer` | preset registry (§4.4); the listing needs a key |
| Google (native) **`api_key`** | `GET {base}/v1beta/models` (`https://generativelanguage.googleapis.com/v1beta/models`) | `x-goog-api-key` | preset registry (§4.4, §4.5); the listing needs a key |
| OpenRouter **`api_key`** | `GET {base}/v1/key` (`https://openrouter.ai/api/v1/key`): its `/v1/models` is public, so a listing would call every key valid | `Authorization: Bearer` | preset registry (§4.4) |
| Kilo **`api_key`** | **none**: its `/gateway/models` is public and it has no key endpoint, so no honest offline check exists and the answer is `unverifiable` ("this provider offers no offline key check") | — | preset registry (§4.4) |

The three OpenAI-compatible rows are one function,
`vendorauth.ValidateOpenAICompatibleAPIKey(probeURL, key)`, and the native Gemini
row is its counterpart `vendorauth.ValidateGeminiAPIKey(probeURL, key)`; in both the
URL is composed by the portal from the account's `base_url` and its preset:
`vendorauth` knows no vendor ids or roots. The rows' provenance is the providers' own API, confirmed live
on 2026-10-10 and still VERIFY-LIVE (§10); the native Gemini row was designed from
Google's documentation and is VERIFY-LIVE in full (§10). As for every api key, they
are probed only by the explicit Test connection, never when the key is saved.

**Classification** is one rule for all of them, the OpenAI-compatible probes
included:

- HTTP **2xx** → `valid`.
- HTTP **401** → `invalid`. This is the only answer that ever counts as a bad
  credential.
- **Everything else** — 403, 404, 429, 5xx, a redirect, a timeout, any transport
  failure → `unverifiable`: the vendor gave no clean answer, which says nothing
  about the credential. Redirects are not followed, so a credential header can
  never be carried to another host.
- **One exception:** for the Anthropic *subscription* probe, **403 is `valid`**. A
  token minted by `claude setup-token` has the inference scope but not
  `user:profile`, so the profile endpoint legitimately refuses it with a 403
  although the token serves inference.
- **Consequence for the OpenAI-compatible providers.** x.ai and Gemini (the shim)
  answer a wrong key with **400**, not 401, so a bad key there reads `unverifiable`
  ("could not verify"), never `invalid`. The one rule is deliberately not bent
  per provider: the price is that a wrong key is not caught on those two, the gain
  that a non-401 answer never reads as `invalid`. A moved endpoint that begins
  answering 401 would still show a false `invalid` on Test connection, which
  blocks nothing, since an api key is not probed when it is saved ([ADR-052](../09-architecture-decisions.md#adr-052--openai-compatible-vendors-are-presets-over-one-openai-client-a-stored-root-url-plus-a-registry-derived-path-prefix) (d)).
- **Native Gemini's wrong-key status is unconfirmed.** Whether the native
  `/v1beta/models` answers a bad key with 400 (`INVALID_ARGUMENT`) like the shim or
  with 401 is VERIFY-LIVE (§10). Under the uniform rule either is safe: a 400 reads
  `unverifiable`, a 401 `invalid`, and nothing else is ever a verdict.

**Fail-soft.** Validation never reduces availability: `unverifiable` neither
blocks an import nor is ever reported as an invalid credential. A probe runs only
at import and on the explicit test action — never on a request path — and is
bounded to 10 seconds. The probes never log or return the credential; the
`detail` is a fixed phrase plus the HTTP status and, only when the response body
carries a short identifier-like error code, that code. The vendor's free-text
message (which may quote the key) and transport error text are never echoed, and
the service scrubs the credential from any detail once more before it leaves.

**At import.** `ConnectVendorAccountImport` runs the matching *subscription* probe
once before it persists (§3.1). The code-paste and device-code connects are not
probed, since the vendor itself has just issued those tokens, and an API key is
probed only by the explicit test, not when it is saved. At import:

- a definitive `invalid` rejects the import with `400
  vendor_account.connect_invalid_credentials` (a 400, never a 401: the portal
  treats a 401 from this API as an expired session). `valid` and `unverifiable`
  persist;
- an access token that is **already expired while a refresh token came with it**
  is not probed at all and reads `unverifiable`: the vendor would answer 401 for
  an account that heals on its first request through the lazy refresh (§3.4), so an
  expired-but-refreshable token is never blocked (a token that has not expired
  and that the vendor answers with 401 is still refused). Without a refresh
  token, an expired token can never heal and is probed like any other;
- **account-id backfill (OpenAI).** If the token's claims carried no
  `chatgpt_account_id`, a `valid` answer from `accounts/check` supplies it
  (`default_account_id`, falling back to the first listed account) together with
  the matching plan type. The probe body is untrusted vendor input and the id is
  later sent back as the `chatgpt-account-id` request header, so it is stored only
  if it is non-empty printable ASCII of at most 128 bytes; an id derived from the
  token wins, and the plan is taken only with the id it belongs to;
- **never-refresh fix.** The expiry derived from the JWT `exp` claim (§3.1) is
  what lets a pasted access token be refreshed at all.

**Test connection.** `POST /api/portal/vendor-accounts/{id}/check` opens the
account's stored credential (an API key, or the access token of the sealed token
set), runs the same probe and returns `VendorConnectionCheck`:
`{status: "valid" | "invalid" | "unverifiable", detail, checked_at}`
([API Surface](../reference/api-surface.md#vendor-accounts-anbieter)). It has no
request body and changes nothing — it does not even refresh a token. It is an
**operate** call (§8): the owner, or a CM of a `shared` or `full` account, and
**never system scope alone**, because it sends the owner's sealed credential to the
vendor from the gateway: letting an arbitrary caller trigger it would turn that
credential into a live-or-dead oracle, and a CM is the one non-owner the owner has
delegated that to. On a **subscription** account it is **owner-only even at
`shared`**, because it opens the single-use OAuth token set (§8.1). A stranger gets the
same `404 vendor_account.not_found` as for an unknown id, a CM of a subscription
account `403 vendor_account.forbidden`; a disabled module answers `409`. The verdict's
`detail` is scrubbed of the credential for every caller. A missing credential (no API key set, subscription not connected) and an
expired-but-refreshable token report `unverifiable` with an explanatory `detail`;
a stored credential that cannot be opened (a lost or never-configured cipher key,
a corrupt blob, a blob sealed under another key) is an error,
`409 vendor_account.credential_unreadable`, not a verdict — a state of the
account that reconnecting fixes, worded about *reading* the credential rather
than the write path's "an encryption key is required to store ...", which would
be wrong for a read-only check and nonsensical on a subscription. The portal's
detail view has a "Test connection" button that renders the verdict inline — success, error, or a
neutral notice for `unverifiable` — and says in so many words that it checks the
credential only, never a particular model, so a chat that fails while the test
reads `valid` points at the model rather than the login. A thrown error (the
check could not run) surfaces as a toast, never as a verdict.

The two subscription endpoints are reverse-engineered and join the other
VERIFY-LIVE constants (§10). A moved or removed endpoint typically answers 404, a
redirect or a 5xx and so degrades to `unverifiable`. Two residual exposures
remain, in opposite directions. An endpoint that starts answering 401 for a good
token would read as a false `invalid` and refuse an import. Conversely, the
Anthropic subscription probe counts **any** 403 as `valid`, so a profile endpoint
that is moved or blocked behind a 403 would pass a bad token; and the reason given
for that exception (a `setup-token` token lacks `user:profile`) is itself inferred
from the scope names, not confirmed against a live token. The 403 rule is
therefore part of the VERIFY-LIVE assumption, like the URLs. The probe URLs are
plain constants, not part of the overridable OAuth `Endpoints`, so correcting
either is a one-line change in `constants.go`.

## 4. Serving

A connected account becomes a routable candidate **without touching the hot
scoring path, the multiplexer, or the `Target` core** beyond a small, additive
dispatch extension. The resolver (`internal/routing/resolver.go`) gains a
vendor-account candidate source consulted for a resolve carrying a known **principal**,
a user or a service token with a service id: it enumerates the accounts the principal
may route to, its **own** accounts first and then the accounts another user **shared**
into a resource group the principal is provisioned into (the grant, §4.6), keeps only
those the principal's **token** may use (§11), and builds a `Target` directly for the
**first** such active account that has a `vendor_account_models` row whose public name
under the token's effective prefix equals the requested model. Reach is intrinsic —
only accounts the grant lets the principal reach are enumerated — so a personal account
can never serve another principal's request, and a shared one only a principal
provisioned into one of its groups whose token named it. Precedence against
self-hosted routes is configurable (§7).

The match is on the **model name only**: the requested name must equal the
**effective prefix plus the row's `upstream_model`**. For an all-access token or an
opted-in account without an override that prefix is the account's own
`model_prefix` (§6.5), so the match is exactly the stored `gateway_model`, a
prefixed account does not answer to the bare vendor id, and two accounts serving
the same vendor model under different prefixes each route to their own account. A
per-token prefix override changes the prefix, and so the name the token matches
on, without touching the stored rows (§11.2). Whatever the prefix, the resolver
sends the vendor the row's `upstream_model`, the bare id, as the target's
`ProviderModel`. The catalog row's `api_flavor` is stored metadata and is **not**
read by the resolver or the listing overlay. What flavor each account serves is
decided instead by the target the resolver builds, giving this served-flavor
matrix:

| Account | Serves | How |
|---|---|---|
| **OpenAI api-key** | the `openai` **and** `anthropic` dialects | `Target.APIFlavors = [openai, anthropic]`, endpoint modes left zero (**translate**): whichever dialect the caller used is translated through the neutral model to OpenAI's `/v1/chat/completions`. **One exception:** an inbound `openai_responses` request (`POST /v1/responses`) has `ResponsesMode = passthrough` and is relayed to `https://api.openai.com/v1/responses` instead (§4.2; verbatim apart from the `model` rewrite and the [provider-switch sanitizing](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)). Chat completions, every other `openai` flavor and the `anthropic` dialect stay translate. **A second exception, for the decision model only** ([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)): a decision request (`POST /v1/decisions`, `POST /v1/systemone`) for `gpt-6-luna` gets the `decisions` flavor added, `DecisionsMode = passthrough` and `SystemOneMode = translate`, and reaches `https://api.openai.com/v1/decisions` (§4.2, *Api-key Decisions*). Its chat dialects stay listed and unchanged: chat completions and the `anthropic` dialect stay translate, and a `/v1/responses` request for it stays the passthrough of the first exception. |
| **Anthropic api-key** | the `openai` **and** `anthropic` dialects | `Target.APIFlavors = [openai, anthropic]`, endpoint modes left zero (**translate**): whichever dialect the caller used is translated through the neutral model to Anthropic's `/v1/messages`. **One exception, the mirror image of the OpenAI one:** an inbound `anthropic_messages` request (`POST /v1/messages`) has `MessagesMode = passthrough` and is relayed to `https://api.anthropic.com/v1/messages` instead (§4.1; verbatim apart from the `model` rewrite and the [provider-switch sanitizing](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)). Chat completions and every `openai` flavor, including `openai_responses`, stay translate. The client's `anthropic-beta` is forwarded verbatim on that relay (§4.1). |
| **Anthropic subscription** | the `openai` **and** `anthropic` dialects | `Target.APIFlavors = [openai, anthropic]`, always with the Claude-Code masquerade (`Masquerade = claude_code`) and the OAuth headers. **An inbound `anthropic_messages` request (`POST /v1/messages`) has `MessagesMode = passthrough`**: it is relayed to `https://api.anthropic.com/v1/messages` with the Claude-Code system block injected as the first `system` block, `Authorization: Bearer <oauth access token>`, and `anthropic-beta` = `oauth-2025-04-20` plus the client's own betas (§4.1). Every `openai_*` flavor stays translate (`MessagesMode` zero): the neutral request is rendered into `/v1/messages` with the masquerade block prepended. |
| **OpenAI subscription** | the `openai` dialect **only** | `Target.APIFlavors = [openai]`. The resolver's flavor guard **skips** an `anthropic`-dialect request to such an account, which then falls through to the standard path and ends `routing.no_model_route`. **One exception, opt-in on both sides** ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380)): with the account's `decision_emulation` and the token's `decisions_emulation`, a decision request for `gpt-6-luna` gets the `decisions` flavor added and both decision modes `emulate`, and is answered by the chat model through structured output (§4.2, *Subscription decision emulation*). |
| **OpenAI-compatible api-key** (x.ai, OpenRouter, Kilo, Google, Custom) | the `openai` **and** `anthropic` dialects, **translate only** | `Target.APIFlavors = [openai, anthropic]`, both endpoint modes left zero: whichever dialect the caller used is translated through the neutral model to the provider's `{prefix}/chat/completions` on the account's own root (§4.4). **No exception**: Responses and Messages passthrough exist only for the native OpenAI and Anthropic accounts, so an inbound `openai_responses` or `anthropic_messages` request is translated like any other. |
| **Google (native) api-key** (`google_native`) | the `openai` **and** `anthropic` dialects, **translate only** | `Target.Provider = vendor_gemini`, `APIFlavors = [openai, anthropic]`, both endpoint modes left zero: whichever dialect the caller used is translated through the neutral model to Gemini's `POST {root}/v1beta/models/{model}:generateContent` (`:streamGenerateContent?alt=sse` when streaming), authenticated with `x-goog-api-key` (§4.5). **No exception**, as for the OpenAI-compatible accounts: there is no passthrough yet (the inbound Gemini endpoint is #204). |

The vendor branch is **skipped entirely** — the request falls through to the
self-hosted path — when the module flag is off, the principal has **no identity the
grant can be asked about** (neither a user id nor, for a service token, a service id),
a **server-override** is set, the request is
**capability-gated** (`RequiredCapabilities` non-empty, e.g. vision/image/speech/transcription)
**with one exception**, or the flavor is **images** (`openai_images`). The exception is a
**decision request**: the decisions flavor with exactly the derived `[any_decision]` list that both
decision endpoints carry (`isVendorDecisionRequest`, [ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)). It is the **one** capability list that
opts into this path, and for it only an OpenAI api-key account's decision model is considered (§4.2,
*Api-key Decisions*); every other list (`image`, `image_edit`, `speech`, `transcription`, and any other)
still skips the branch, and a request on the decisions flavor **without** the `[any_decision]` list is
declined too (previously such a request, carrying no list, would have been admitted and matched a vendor
model by name). A speech request (`/v1/audio/speech`,
flavor `openai_audio`) is kept off this path by the capability list alone: the
check has no `openai_audio` twin of the images test, so the speech handler always
sets `RequiredCapabilities = ["speech"]`
([ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)),
and a transcription request (`/v1/audio/transcriptions`, the same flavor) likewise
always sets `RequiredCapabilities = ["transcription"]`
([ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)).
That the resolver and the listing overlay
agree on what each account serves is what makes the "served-flavors parity"
between dispatch and the model listing (§6.7) meaningful.

One further skip is per account, not per request: an **active `subscription`
account does not serve while `vendor_subscriptions_enabled` is off** (§7). It falls
through to the standard path exactly like a `needs_reconnect` account (a same-named
self-hosted mapping, or `routing.no_model_route`), and the listing overlay applies the
identical skip (§6.7), so the two move together and parity holds in both states. An
`api_key` account is untouched.

A token that has **not** been opted in does not skip the branch: it runs, enumerates
the accounts the principal can reach, and `TokenVendorPrefix` denies every one of them
(§11.2), so it matches nothing and the request falls through to the self-hosted path
all the same.

`Target` carries four vendor fields, all empty/false for an ordinary AI-server
target:

| Field | Meaning |
|---|---|
| `VendorAccountID` | Names the serving account, for usage attribution (§5) and for the dispatch layer to resolve the subscription bearer. Set on **every** vendor target, api-key included. |
| `Subscription` | `true` only on a subscription (OAuth) target. **This**, not `VendorAccountID`, is the subscription-bearer trigger, so an api-key target that also carries a `VendorAccountID` keeps using its sealed `APIToken`. |
| `ExtraHeaders` | A small static header set attached to the upstream request (§4.1/§4.2). |
| `Masquerade` | `""` (none) or `claude_code` (`routing.MasqueradeClaudeCode`), which makes the Anthropic client put the required Claude-Code system block first: prepended to the rendered request on the translate path, injected into the relayed body on the passthrough path (§4.1). |

Four provider kinds select the client at dispatch: `vendor_openai`
(`ProviderVendorOpenAI`, the api-key OpenAI path via the existing
OpenAI-compatible client, which the five OpenAI-compatible vendors reuse as well,
§4.4), `vendor_anthropic` (`ProviderVendorAnthropic`, the
native Anthropic Messages client, used for an Anthropic account whether api-key or
subscription), `vendor_openai_subscription`
(`ProviderVendorOpenAISubscription`, the ChatGPT backend) and `vendor_gemini`
(`ProviderVendorGemini`, the native Gemini `generateContent` client of a
`google_native` account, §4.5). The Gemini kind has two paths. The one built is
**translate**: the neutral request is rendered into `generateContent` and the answer
parsed back. The other, a lossless **passthrough** of Gemini's own wire (the inbound
Gemini endpoint where a Gemini-shaped client such as Antigravity connects), is
deferred to #204: the client already implements `NativeProxyClient` for it, and the
translation package it will reuse is the one the translate path uses.

### 4.1 Anthropic

- **`anthropic-version: 2023-06-01`** on every call. The native client sets it
  itself, on the translate path and on the native relay alike, rather than relying
  on the resolver's target to carry it; a target `ExtraHeaders` value still wins
  (the subscription target repeats it).
- **api_key**: the credential rides the `x-api-key` header.
- **subscription**: `Authorization: Bearer <oauth-access-token>` plus
  `anthropic-beta: oauth-2025-04-20` (on the passthrough, merged with the client's
  own betas), plus the **Claude-Code masquerade** — the request's system content
  is prefixed with the exact block
  `You are Claude Code, Anthropic's official CLI for Claude.`, which the OAuth
  Messages path requires (rendered into the request on the translate path,
  injected into the relayed body on the passthrough path). Endpoint
  `https://api.anthropic.com`.

Anthropic serves only `/v1/messages` (not `/v1/chat/completions`). Two paths reach
it, both through the **native Anthropic Messages client**
(`internal/provider/anthropic_messages.go`):

- **Translate (the default).** A vendor target leaves `MessagesMode` zero, bar the
  `anthropic_messages` case below, so the OpenAI dialect is translated through the
  neutral model into `/v1/messages`: the client renders the neutral `inference`
  request to a `/v1/messages` body and parses the response/SSE back. It renders and
  parses itself rather than importing `internal/compat` (an architecture-test
  boundary). This serves chat completions and every `openai` flavor to any
  Anthropic account, api-key or subscription (a subscription's rendered request
  carries the masquerade block). Prompt caching on this path is opt-in and gated
  by its own system setting (*Translate prompt caching*, below).
- **Native passthrough, api-key and subscription.** The client also implements the
  native-proxy interface (`ProxyNative`), and the resolver selects it for exactly
  one case: an inbound `anthropic_messages` request to an Anthropic account,
  **api-key** (*Api-key Messages passthrough*, below) or **subscription**
  (*Anthropic subscription Messages passthrough*, below). The vendor's
  passthroughs are therefore four: the OpenAI subscription's and the OpenAI
  api-key account's `/v1/responses` (§4.2), and the Anthropic api-key and
  subscription accounts' `/v1/messages`.

#### Api-key Messages passthrough

An inbound **Anthropic Messages** request (`POST /v1/messages`, also served as
`/anthropic/v1/messages`; the **fine** `anthropic_messages` flavor) to an Anthropic
**api-key** account is relayed **verbatim** (bar the `model` rewrite and the
[provider-switch sanitizing](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)) to the platform's
`https://api.anthropic.com/v1/messages` rather than translated. The translate path
parses the request into the provider-neutral model and renders it back, and that
model carries only what the chat-style dialects share, so everything else is lost
on the way: the structured `system` array collapses to a single string and its
`cache_control` markers are dropped (so prompt caching never engages), the
request's `thinking` setting, `metadata` and `top_p`/`top_k` are never read,
tools are reduced to name, description and input schema (a typed server tool loses
its `type`), `document` blocks and images inside a tool result are skipped, and a
replayed `thinking` block is reduced to its text without its signature. A Claude
Code or SDK client that sends those fields would silently get a different request
upstream. The resolver sets `MessagesMode = passthrough` for exactly this one case
(`vendorAccountTarget`, keyed on the vendor being Anthropic and the fine flavor
being `anthropic_messages`, as the OpenAI target is keyed on the Responses flavor),
and everything downstream is the existing native-passthrough layer: `tryProxyNative`
reading the target's mode through `endpointModeFor`, the Anthropic client's
`ProxyNative`, the account's opened sealed key sent as `x-api-key`
(`upstreamAuthCtx`), and the usual usage attribution to the serving account (§5).

- **Only `model` is rewritten, plus one removal.** It is set to the account's bare upstream id, which
  equals the requested name when the account has no prefix. `system`, `tools`,
  `thinking`, `cache_control`, `metadata` and everything else reach Anthropic as the
  client wrote it, with one exception: assistant `thinking` blocks Anthropic cannot
  verify (an empty `signature`, or after a 400 ``Invalid `signature` in `thinking`
  block`` the blocks of another account or vendor) are removed from the replayed
  history and the request is retried once, see [provider-switch sanitizing](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough) ([ADR-105](../09-architecture-decisions.md#adr-105--a-provider-switch-drops-foreign-reasoning-from-the-replayed-history-shape-rules-then-one-optimistic-retry-and-a-per-session-memo)). The relay is value-lossless rather than byte-identical when a
  rewrite happens (key order may change). The response and its SSE are relayed
  unchanged and are not rewritten back (§6.5).
- **The headers are the gateway's, bar one.** Besides `Content-Type`, the
  upstream request carries `x-api-key` (the opened credential) and
  `anthropic-version: 2023-06-01`, which `ProxyNative` guarantees itself, so a
  target that forgot it cannot make Anthropic answer 400. There is **no**
  `Authorization` bearer and **no** Claude-Code masquerade block, both being
  subscription-only, and the resolver's target sets no `ExtraHeaders` for this
  path. The one value taken from the inbound request is the client's
  `anthropic-beta` (*Client `anthropic-beta` on the Messages passthrough*, below);
  an api-key target has no beta of its own, so that is the whole header, and a
  request without one sends none. No other inbound header is forwarded, the
  client's own `anthropic-version` included. The response side is the same
  allowlist as the subscription relay below (`retry-after`, `x-should-retry`, and the
  entitlement- and switch-gated `anthropic-ratelimit-unified-*` family). Redirects from the
  upstream are not followed, because net/http strips `Authorization` but not `x-api-key` when a
  redirect leaves the host.
- **Verbatim in body and in beta opt-in, pinned in version.** A beta-gated body
  feature (for example a `context_management` field) reaches Anthropic together
  with the opt-in the client sent for it. The one header the relay does not take
  from the client is `anthropic-version`, which stays the gateway's pin.
- **Unchanged:** chat completions and every `openai` flavor to an Anthropic api-key
  account (still translated to `/v1/messages`; an inbound `openai_responses` request
  there has no Responses surface to pass through to), an `anthropic_messages` request
  to an **OpenAI** account (still translated to `/v1/chat/completions`) and the
  `count_tokens` utility route (a local estimate that never reaches an upstream).
- **Subscription account.** An Anthropic *subscription* account takes the same
  passthrough for an inbound Messages request, with the one body edit this api-key
  relay never makes: the Claude-Code system block (*Anthropic subscription
  Messages passthrough*, below).
- **Behaviour change.** A request the translate path tolerated or reshaped now
  meets Anthropic's own validation, because Anthropic receives the body as the
  client wrote it. The relay was exercised against a stub upstream, not a live
  Anthropic key.
- **Create-only.** Only `POST /v1/messages` (and its `/anthropic/v1/messages`
  alias) is relayed to the vendor. The gateway registers no other Anthropic route
  that relays to one, so a client cannot call, say, the Message Batches API through
  an account.

#### Client `anthropic-beta` on the Messages passthrough

On **either** Anthropic passthrough, api-key or subscription, the client's
`anthropic-beta` header reaches Anthropic instead of being dropped. A Claude Code
or SDK client uses it to opt into beta features (interleaved thinking, a larger
context window, `context_management`, ...), and a beta-gated field that arrives
without its opt-in is rejected or ignored upstream. `proxyNative` builds the
upstream call's context through `upstreamAuthCtxWithHeaders`, fed by
`anthropicPassthroughHeaderOverrides`:

- **Gate.** Only a target whose provider is the Anthropic vendor client **and**
  whose `MessagesMode` is `passthrough`, and only when the client's header carries
  at least one non-blank token. An OpenAI or self-hosted target, and the translate
  path (a translated request is the gateway's own rendering, which has no use for
  the client's beta), forward nothing, and a request without a client beta goes
  out exactly as it would have before.
- **Merge.** The value sent is the target's own static `anthropic-beta` (none for
  an api-key target, `oauth-2025-04-20` for a subscription one) followed by the
  client's tokens. Each header value (a client may repeat the header) is split on
  commas, each token is trimmed, empty tokens are dropped, and a token is kept
  only the first time it appears (an exact, case-sensitive match); the result is
  comma-joined with no spaces. A subscription's OAuth opt-in is therefore always
  present, and present once, even when the client names it too.
- **Per-request copy.** The merged value is overlaid on a per-request copy of the
  target's `ExtraHeaders` (a differently-cased spelling of the header is replaced,
  not sent beside it). The shared resolved `Target` is never mutated, and the
  api-key and subscription credential paths (§4.3) are used unchanged.
- **Verbatim, not allow-listed.** Issue #188 proposed forwarding an *allow-listed*
  `anthropic-beta`; the implementation forwards the client's tokens **verbatim**
  instead (an open list). That matches the other lossless passthroughs (the
  gateway does not curate what a client's body may carry) and Anthropic's own
  guidance for a gateway in front of Claude Code, which is to pass the client's
  `anthropic-beta` through. An allow-list would also go stale silently: a beta the
  gateway has not heard of would be dropped without a trace, the very loss the
  passthrough exists to remove, and keeping the list current would be upkeep for
  no protection the vendor does not already apply.
- **Deliberate consequence: any client of the account can opt it into any beta.**
  Because the tokens are forwarded verbatim, a gateway client (anything holding a
  token that routes to the connected account) can request **any** Anthropic beta
  for it, **including billing-affecting ones**: a beta that changes how a request
  is billed, or that the account's plan does not include, is sent exactly as the
  client names it, and whether it is accepted is Anthropic's to decide, its answer
  being relayed as-is. This is the intended behavior of an open list, not a
  defect. The exposure is bounded by who can reach the account: while it is personal
  (§1) the clients are its owner's own tokens and portal chat, and once it is shared
  (§1.1) they also include every borrowing token that named it (§11), so a share is a
  grant to spend the owner's account on any beta the vendor will accept.
- **`anthropic-version` stays pinned.** The client's own `anthropic-version` is
  **not** forwarded; `ProxyNative` sends the gateway's `2023-06-01` (the
  subscription target repeats the same value in its `ExtraHeaders`). The version
  is the one the body format is tied to, whereas a feature opt-in is
  `anthropic-beta`'s job.

#### Anthropic subscription Messages passthrough

An inbound **Anthropic Messages** request (`POST /v1/messages`, also served as
`/anthropic/v1/messages`; the **fine** `anthropic_messages` flavor) to an Anthropic
**subscription** account is relayed to `https://api.anthropic.com/v1/messages`
rather than translated, for the same reason as the api-key relay above: the
translate path parses the request into the neutral model and renders it back, and
loses everything that model cannot carry (the structured `system` array and its
`cache_control`, `thinking`, `metadata`, server tools, ...). The resolver sets
`MessagesMode = passthrough` for exactly this one case
(`vendorSubscriptionAnthropicTarget`, keyed on the **fine** request flavor, since
the coarse `apiFlavor` folds every `openai_*` flavor together, exactly as
`vendorSubscriptionOpenAITarget` is keyed). Every `openai_*` flavor to the same
account is still translated. The target keeps everything a subscription target
carries (`Subscription`, `Masquerade = claude_code`, the `anthropic-version` and
`anthropic-beta: oauth-2025-04-20` `ExtraHeaders`), and the rest is the existing
native-passthrough layer: `tryProxyNative` reading `MessagesMode` through
`endpointModeFor`, `subscriptionAuthCtx` resolving the OAuth bearer (§4.3), the
Anthropic client's `ProxyNative`, and the usual usage attribution to the serving
account (§5).

- **What reaches Anthropic.** `Authorization: Bearer <oauth access token>` (no
  `x-api-key`), `anthropic-version: 2023-06-01` once, `Content-Type`, and
  `anthropic-beta` = `oauth-2025-04-20` followed by the client's own tokens,
  deduplicated (*Client `anthropic-beta`*, above). No other inbound header is
  forwarded. The response and its SSE are relayed unchanged and are not rewritten
  back (§6.5), except that the Messages passthrough forwards a response-header
  allowlist to the client: `retry-after` and `x-should-retry` always, and the
  `anthropic-ratelimit-unified-*` family only for a caller entitled to the account's
  figures whose token has `send_usage_limits`. On inference those are the account owner, a community manager of a
  `shared`/`full` account, or anyone when the owner opted in
  (`share_usage_with_members`); inference tokens never carry system scope, which
  matches what the same principal sees in the portal without elevation
  (`rateLimitFiguresEntitled`). The `anthropic-ratelimit-requests-*` /
  `anthropic-ratelimit-tokens-*` headers, request ids and every other upstream
  response header are dropped. Redirects are not followed, as for the api-key relay.
- **The body is verbatim except three edits.** The gateway layer rewrites `model` to
  the account's bare upstream id (equal to the requested name when the account has
  no prefix) and removes the replayed `thinking` blocks Anthropic cannot verify
  (an empty `signature`; after a 400 ``Invalid `signature` in `thinking` block``,
  every thinking block of the history, with one retry), see [provider-switch sanitizing](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough) ([ADR-105](../09-architecture-decisions.md#adr-105--a-provider-switch-drops-foreign-reasoning-from-the-replayed-history-shape-rules-then-one-optimistic-retry-and-a-per-session-memo)). `AnthropicClient.ProxyNative` then **injects the Claude-Code block**
  the OAuth Messages path requires: the exact
  `{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}`
  becomes the **first** `system` block (the same block the translate path renders,
  so the two paths cannot drift). It happens only when the target's `Masquerade`
  is `claude_code`; an api-key target's body is never touched, byte for byte. How
  the client's `system` is handled:

  | Client `system` | Sent upstream |
  |---|---|
  | absent, `null` or `""` | `[block]` |
  | a non-empty string `s` | `[block, {"type":"text","text":s}]` |
  | an array not starting with the block (including `[]`) | the block prepended; every existing block kept as written, `cache_control` included |
  | an array whose first element is already a `text` block with exactly the Claude-Code text (any other field on it, such as `cache_control`, is ignored) | **unchanged**: no block is added, so the injection is idempotent and a real Claude Code client is not doubled |
  | anything else (the body is not a single JSON object, or `system` is an object, number or bool) | **unchanged** (fail-open): Anthropic's own 400 is the answer, not a gateway-made one |

- **Value-lossless when edited.** An edited body is decoded with `UseNumber` and
  re-marshalled, so every value (a large integer, a float's exact spelling such
  as `1.50`, every client field, `cache_control` and all) arrives as the client
  wrote it. Only object key order (nested objects included) and insignificant
  whitespace and escaping may change, and a body that needs no injection (the
  idempotent and fail-open rows above) keeps the exact bytes the gateway layer
  handed to the provider client, which are the client's own unless `model` needed
  its rewrite. The payload capture records the body as the client sent it, before
  either edit.
- **Behaviour change.** A request the translate path tolerated or reshaped now
  meets Anthropic's own validation, because Anthropic receives the body as the
  client wrote it. The relay was exercised end to end against a stub upstream
  (bearer, merged beta, block first with the client's `system` and `cache_control`
  intact, body otherwise verbatim, SSE byte for byte, usage attributed to the
  account), not against a live Anthropic OAuth session.

**Scope decision: no CLI-fingerprint headers.** The passthrough sends **none** of
the headers a real Claude Code client sends to identify itself: no `x-app: cli`,
no `claude-cli` `User-Agent`, no `X-Stainless-*` SDK headers and no outbound
`X-Claude-Code-Session-Id`, and the client's own copies of them are not forwarded
(only `anthropic-beta` is taken from the inbound request). It therefore keeps
exactly the **same impersonation depth as the existing translate masquerade**
(the system block, the OAuth beta and the bearer), just lossless. Whether
Anthropic's OAuth path checks anything beyond that is unknown, and a deeper
fingerprint set is a **VERIFY-LIVE** follow-up that would sit behind its own flag,
not something this passthrough does by default.

**VERIFY-LIVE.** The subscription OAuth path is reverse-engineered and has not been
confirmed against a live account (§10): that Anthropic accepts the injected block
together with the merged `anthropic-beta` is assumed, on the same footing as the
translate path it replaces. The idempotency assumes that a real Claude Code client
sends the exact Claude-Code block as `system[0]`. If a client version puts some
other block ahead of its own Claude-Code block, the gateway cannot tell and
**prepends a second copy** of the block, so Anthropic would see the Claude-Code
line twice; whether it objects is likewise unverified.

#### Translate prompt caching

Anthropic caches a prompt prefix only where the request marks it with a
`cache_control` breakpoint. The **native passthrough** relays the client's own
`cache_control` untouched (above), so a client that already marks its prompts, such
as Claude Code, caches without any help from the gateway. The **translate** path
renders the request itself from the neutral model and used to emit no breakpoint at
all, so every translated call (an OpenAI-dialect client, the portal chat) paid full
price for the same system prompt, tool list and earlier turns on every round. The
translate path can now place the breakpoints itself, behind the
**`anthropic_prompt_caching_enabled`** system setting: a bool, **off by default**,
**experimental**, edited as the "Anthropic prompt caching" toggle (de: "Anthropic
Prompt-Caching") on the System settings page. The decision and its rejected
alternatives are [ADR-051](../09-architecture-decisions.md#adr-051--anthropic-translate-prompt-caching-is-flag-gated-decided-at-the-gateway-by-a-hybrid-auto-switch-and-placed-by-the-provider).

**The decision is made at the gateway, the placement at the provider.**
`Server.applyAnthropicCachePolicy` (`internal/gateway/anthropic_cache_policy.go`) is
called from both dispatch hooks, the non-streaming `complete` and the streaming
`beginStream`, after the target's `ProviderModel` is applied. It writes the verdict
onto the **upstream** copy of the request only (the client-facing request that is
echoed back and recorded in usage is never touched) as
`inference.Request.PromptCache`, a `*PromptCacheDirective{Enabled, TTL}` tagged
`json:"-"`: internal, never parsed from or serialized to a client body. The Anthropic
client's `anthropicRequestBody` only **honors** the directive and holds no policy of
its own. A request with no directive (or `Enabled=false`) renders byte-identically
to one built before this feature.

**The hybrid auto-switch.** The directive is set only when **all four** hold, so
caching turns on exactly where the prefix is both big enough to be cached and likely
to be re-sent:

| # | Condition | Why |
|---|---|---|
| 1 | The target is an **Anthropic translate** target: `routing.ProviderVendorAnthropic`, which covers **both** the api-key and the subscription account (the subscription differs only in `Subscription`/`Masquerade`, which the builder already handles). | Only this path renders the body from the neutral request, so only it can carry a directive. A native `/v1/messages` passthrough never reaches the dispatch hooks. |
| 2 | The conversation is **likely to be reused**: it already carries an **assistant turn** (at least the second round of an exchange), **or** it is a **portal-chat session** (`SessionSource == "chat"`, whose next message re-sends this one). | A cache write is billed at a premium over plain input, so a prefix nothing re-reads costs more cached than not. A large **one-shot** is therefore never cached. |
| 3 | The **`anthropic_prompt_caching_enabled`** flag is on. | The master switch. |
| 4 | The **estimated prefix** reaches the model's cacheable minimum. | Below it Anthropic ignores `cache_control` for free, so marking such a request gains nothing. |

The cheap structural checks (1, 2) run first, then the flag, and the O(prompt)
estimate last, so a non-Anthropic or one-shot request pays almost nothing.

- **The flag read is cached at the gateway.** The system-settings store read is an
  uncached full-table `SELECT` and the policy runs on every Anthropic translate
  dispatch, so it goes through `anthropicPromptCachingEnabledCached`: a **5 s TTL**
  cache (`anthropicPromptCachingFlagTTL`) that `handleSystemSettings`
  **invalidates on a PUT that carries the key**, so a portal toggle applies on the
  next request and the TTL only bounds an out-of-band change (a direct database
  edit). The same trade-off, and the same value, as the vendor flags' cache (§7). A
  gateway with no portal, or an unreadable setting, reports **off**: the feature is
  opt-in, so it fails closed. (`portal.Service.AnthropicPromptCachingEnabled` itself
  reads the store on every call; the hot path does not use it directly.)
- **The model minimum** (`anthropicCacheMinTokens`, matched on the upstream model
  id): **4096** tokens for the Opus 4.6 / Opus 4.5 / Haiku 4.5 families, **2048** for
  Opus 4.7, **512** for the Opus 5 / Sonnet 5.5 / Haiku 5.5 / Fable 5 families, and
  **1024** for everything else, including an **unknown** model (the conservative
  default).
- **The estimate** (`estPrefixTokens`) is a cheap `chars / 4` over the message text
  parts, the tool-call names and arguments, and the tool names and descriptions. It
  deliberately does **not** measure tool parameter schemas (that would need a
  marshal per request), so it errs **low, never high**; a low estimate merely skips
  the markers, which is today's behavior.

**Placement** (`anthropicRequestBody`, `internal/provider/anthropic_messages.go`).
With an enabled directive the builder places **at most two** breakpoints:

1. **The last system block.** `system` is rendered as a **block array**
   (`anthropicSystemFieldCached`) with `cache_control` on its last block. On the
   plain path the joined system/developer text becomes one text block; for the
   subscription masquerade the array already exists, its first block (the
   Claude-Code line) is left untouched and the **last** block carries the marker
   (when there is no caller system text, that single Claude-Code block is the last
   block and carries the marker; its text is unchanged).
   Anthropic's cache covers `tools`, then `system`, then `messages`, in that order,
   so this one marker caches **the tool list and the system prompt**, the stable
   prefix. A request with no system text and no masquerade has no system block, and
   only the turn marker is placed.
2. **The last content block of the latest turn** (the final message after
   consecutive same-role turns are merged). It caches the whole conversation up to
   it, so the next round, which re-sends that conversation and appends a turn, reads
   everything before its new turn from the cache. The marker moves forward each
   round.

The marker is `{"type":"ephemeral"}`: the **5-minute** TTL **only** in v1. The
directive's `TTL` field exists and is reserved for `"1h"`, but nothing emits a
`ttl` today; the 1-hour TTL needs Anthropic's extended-cache-TTL beta header on the
translate request and is a deferred follow-up (ADR-051).

**Prefix stability is a correctness requirement.** A cache read lands only when the
prefix is **byte-identical** from one round to the next: any change ahead of a
breakpoint (the system text, the tool order or a tool's schema, an earlier turn)
invalidates everything after it, and the request then pays the write premium again
for nothing. The render is therefore deterministic (struct-ordered fields, tool
schemas marshalled from maps in sorted key order, no per-request value such as a
timestamp or id ahead of a marker), and
`TestAnthropicCachedPrefixIsStableAcrossTurns` pins it: the same request renders to
the same bytes repeatedly, and the `system` and `tools` fields and the leading
messages of a longer follow-up are identical to the earlier round's, for both the
api-key and the masquerade target. One known limit: Anthropic looks back a bounded
number of content blocks from a breakpoint for an earlier cache entry, so a **single
turn that adds a long run of blocks** can fall outside that window and miss the
previous write; extra intermediate breakpoints for that case are a deferred
follow-up.

**Observability, and no Activity change.** The Anthropic client already parses
`cache_read_input_tokens` and `cache_creation_input_tokens` from the response usage,
and the gateway stores them as `usage_events.cached_tokens` (read) and
`cache_write_tokens` (write), disjoint from the fresh `input_tokens`
([Telemetry](telemetry-usage-observability.md)). Turning the flag on therefore
needs no display work: the **cache-read** stat tile and the grouped-view column are
already visible by default and now simply populate, while the **cache-write** tile
and column stay hidden by default (a manual drill-down in the column and tile
pickers; the per-request table's cache columns are likewise opt-in there).

**Scope.** Translate only. The native passthrough is untouched, as above. The
setting has no effect on an OpenAI account or on a self-hosted route, and because an
Anthropic target exists only through a vendor account, it matters only in a
deployment that has the vendor-accounts module on (§7).

### 4.2 OpenAI

- **api_key**: `https://api.openai.com` via the existing OpenAI-compatible client,
  `Authorization: Bearer`. The target's endpoint modes are zero (translate), so
  chat completions, every other `openai` flavor and the `anthropic` dialect are
  **translated to `/v1/chat/completions`** — with one exception, the lossless
  Responses passthrough described below.
- **subscription**: the ChatGPT backend,
  `https://chatgpt.com/backend-api/codex`, which speaks the **Responses protocol
  only**. Static headers `OpenAI-Beta: responses=experimental` and
  `originator: codex_cli_rs`; the per-account `chatgpt-account-id` header is added
  at dispatch from the sealed token set (not baked into the shared `Target`, which
  is copied before the per-request header is added). A token set without an
  account id falls back to the access token's `chatgpt_account_id` claim, held to
  the import's check (non-empty printable ASCII, at most 128 bytes; a failing
  claim is dropped, never sent). No masquerade.

The subscription path splits by the inbound request shape:

- An inbound **Codex `/v1/responses`** request has `ResponsesMode = passthrough`
  set by the resolver (from the **fine** `openai_responses` flavor), so it is
  relayed **verbatim** to the ChatGPT backend's `/responses` (value-lossless; the
  edits are the request's `model` field, set to the bare vendor id when the account
  has a prefix, and the removal of replayed `reasoning` items the backend cannot
  read (an empty `encrypted_content`, a non-empty `content`; after a 400
  `invalid_encrypted_content`, every encrypted blob of the history, with one
  retry; see [provider-switch sanitizing](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough) ([ADR-105](../09-architecture-decisions.md#adr-105--a-provider-switch-drops-foreign-reasoning-from-the-replayed-history-shape-rules-then-one-optimistic-retry-and-a-per-session-memo))), and the response is not rewritten back, §6.5, except for the response-header allowlist: `retry-after` and `x-should-retry` always, and the Codex `x-codex-*` rate-limit family only for a caller entitled to the account's figures, see [Codex usage-limit display](compatibility-and-inference.md#95-codex-usage-limit-display)). It is
  `Target.Subscription` that makes `endpointModeFor` select the **bare** `/responses`
  path (not `/v1/responses`); an api-key OpenAI target, whose `Subscription` is
  false, is unaffected and keeps the platform `/v1/responses` (*Api-key Responses
  passthrough*, below).
- Any other OpenAI flavor (chat completions, **portal chat**) is **translated** by
  a new outbound **OpenAI Responses translate client**
  (`internal/provider/openai_responses.go`): it renders the neutral request to a
  Responses body, POSTs the same bare `/responses` path, and parses the Responses
  SSE back to the neutral model.

The ChatGPT backend is far stricter than the public Responses API, so the
subscription translate client always sends what the Codex CLI always sends,
whatever the inbound request carried (REVERSE-ENGINEERED / VERIFY-LIVE):
`store: false` (a body without `store` defaults to `true`, which the
subscription backend rejects
with a 400), `include: ["reasoning.encrypted_content"]` (so reasoning round-trips
while nothing is stored), and a `reasoning` object — the request's effort, else
`medium` (a portal chat carries none, and the subscription catalog is the
reasoning-only gpt-5 family). `instructions` and `max_output_tokens` stay omitted
when empty. A non-2xx answer keeps the usual status → sentinel mapping
(401/403 → `ErrAuthRejected`, 503 → `ErrUpstreamStarting`, else `ErrUnavailable`)
and now also carries a bounded (4 KiB), single-line snippet of the vendor's error
body in the returned error and in the payload capture, because the backend states
why it refused a request only there.

#### Api-key Responses passthrough

An inbound **OpenAI Responses** request (`POST /v1/responses`, the **fine**
`openai_responses` flavor) to an OpenAI **api-key** account is relayed
**verbatim** (bar the `model` rewrite and the
[provider-switch sanitizing](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)) to the platform's `https://api.openai.com/v1/responses` rather than
translated to `/v1/chat/completions`, which cannot carry what a Responses client
sends (tools, reasoning, `previous_response_id`, `store`, `include`, ...). The
resolver sets `ResponsesMode = passthrough` for exactly this one case
(`vendorAccountTarget`, keyed on the fine flavor exactly as the subscription
target is), and everything downstream is the existing native-passthrough layer:
the OpenAI-compatible client's native relay, `endpointModeFor` choosing the
standard `/v1/responses` (a non-subscription OpenAI vendor target), the account's
opened sealed key as the `Authorization: Bearer`, and the usual usage attribution
to the serving account (§5).

- **Only `model` is rewritten, plus one removal.** It is set to the account's bare upstream id,
  which equals the requested name when the account has no prefix. The rest of the
  body reaches OpenAI as the client wrote it, except that replayed `reasoning`
  items the platform cannot read are removed and the request retried once after
  a 400 `invalid_encrypted_content` (the same rules as the subscription relay,
  [provider-switch sanitizing](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough) ([ADR-105](../09-architecture-decisions.md#adr-105--a-provider-switch-drops-foreign-reasoning-from-the-replayed-history-shape-rules-then-one-optimistic-retry-and-a-per-session-memo)); the api-key behavior is VERIFY-LIVE, not probed), **including `store`, `include` and
  `previous_response_id`**: `store: false` is **not** forced here, because that
  is a requirement of the subscription backend, imposed by the subscription
  *translate* client only (above). The relay is value-lossless rather than
  byte-identical when a rewrite happens (key order may change). The response and
  its SSE are relayed unchanged and are not rewritten back (§6.5), except that the Responses passthrough forwards a
  response-header allowlist to the client: `retry-after` and `x-should-retry` always, and the Codex `x-codex-*` rate-limit
  family only for a caller entitled to the account's figures whose token has `send_usage_limits`, by the same rule as the Anthropic one
  ([Codex usage-limit display](compatibility-and-inference.md#95-codex-usage-limit-display)). Request ids, organization ids,
  `x-ratelimit-*` and `x-codex-turn-state` are not forwarded.
- **Unchanged:** chat completions and every other `openai` flavor to an api-key
  account, the `anthropic` dialect to any account, the **Anthropic** api-key
  account (an inbound Responses request there still translates to `/v1/messages`;
  there is no Responses surface to pass through to) and the whole subscription
  path.
- **Behaviour change (VERIFY-LIVE).** A model that the platform serves only over
  Chat Completions — for example `gpt-4o-search-preview` or
  `gpt-4o-audio-preview` — worked for a Responses client through the old
  translate path and would now **fail** on `/v1/responses`, where OpenAI rejects
  it. This is the expected cost of forwarding to the real Responses endpoint,
  not a regression to chase in the relay. Such ids are not excluded by the
  discovery heuristic (§6.1), so they can appear in an account's catalog. Which
  models the platform's `/v1/responses` accepts is OpenAI's to change and has
  not been checked against a live key; chat completions to the same model are
  unaffected.
- **Create-only.** Only `POST /v1/responses` (and its `/openai/v1/responses`
  alias) is registered. The follow-up routes `GET`/`DELETE /v1/responses/{id}`,
  `POST /v1/responses/{id}/cancel` and `GET /v1/responses/{id}/input_items` are
  not registered on the gateway and answer 404, so a client that stores a
  response and later fetches, cancels or lists its input items through the
  gateway cannot. The translate path never supported them either; proxying them
  is a documented follow-up, not part of this passthrough.
  `previous_response_id` itself rides the create body and so reaches OpenAI
  intact.

#### Api-key Decisions

A **decision request** to an OpenAI **api-key** account is served by the platform's
`https://api.openai.com/v1/decisions` ([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373), Phase 4 of issue #373; the
endpoints are [Compatibility & Inference §3.9 and §3.10](compatibility-and-inference.md#39-system-one-decisions)).
Both decision endpoints reach it: `POST /v1/decisions` is **passed through**, and `POST /v1/systemone` is
**translated** to it and back (§3.9 item 11). Nothing about the account changes; the vendor path just
learns one more kind of request.

- **Which models.** A model is a decision model when its account is an OpenAI api-key account and its row's
  **upstream** id (the id sent to OpenAI, never the gateway name, so a prefix renames a model and does not make
  one) is in a **fixed allowlist**: `routing.IsOpenAIDecisionModel`, today exactly `gpt-6-luna`
  (`routing.IsVendorDecisionModel` adds the account test). The set is an unexported map in
  `internal/routing/vendor_decisions.go`: there is **no portal flag, no stored row and no operator setting**,
  so a new decision model is a code change. The match is exact (no prefix, no case folding).
- **Admission.** `vendorAccountRoutingEligible` admits the request when it is a decision request
  (`vendorCapabilitiesEligible`). `vendorAccountServes` then keeps its usual gates (the account **active**, the
  token's §11 access and the token-effective prefix, which are **unchanged**, and the subscription skip) and adds
  one: for a decision request only an OpenAI api-key account passes (`isVendorDecisionAccount`), **before any
  model row is read**, so an Anthropic, Gemini, OpenAI-compatible or **subscription** account is never asked for
  its rows. The model row then decides (`vendorAccountModelTarget`): a decision model builds a target, any other
  row of the account fails closed and the next account is tried. A name matches on the effective public name
  exactly as in §4.
- **The target.** `withVendorDecisionRoute` takes the ordinary api-key target and adds `decisions` to its
  `APIFlavors`, sets `DecisionsMode = passthrough` and `SystemOneMode = translate`, and marks it
  `VendorDecisionModel`. The kind stays `vendor_openai`, which is a
  `DecisionsPassthroughCapableKind`. A **chat** request for the same model builds the unchanged target, so
  `gpt-6-luna` stays a chat model of the account.
- **Verdicts without a mapping.** A vendor target has no mapping and so no capability rows. The post-resolve
  route step (`decisionVerdicts`) therefore synthesizes them with **no store read**: `decision = false`,
  `decision_openai = true`. `routing.EffectiveDecisionsRoute` then gives passthrough for
  `/v1/decisions`, and `routing.EffectiveSystemOneRoute` gives translate for `/v1/systemone`. A vendor target
  that is not a decision model answers no to both.
- **The relay.** Both endpoints send `upstreamPath` = `/v1/decisions` to `https://api.openai.com`, with the
  account's opened sealed key as `Authorization: Bearer` (§4.3), through the same native relay as a self-hosted
  `vllm`: a `/v1/decisions` passthrough uses the streaming copier unless the token opted into confidence
  normalization, and only the `/v1/systemone` translate route and a normalizing token take the buffered answer path (§3.10 item 7). The `/v1/systemone` body is rewritten by the reverse translator
  (§3.9 item 12) and a vendor answer that refuses a question is the gateway's 422 `systemone.refused`.
- **Usage.** The row carries the serving `AccountID`, the route in `provider_path` (`/v1/decisions` for both
  routes, since both reach the vendor's endpoint) and the tokens read from the answer, **cached and cache-write
  tokens included**. The row's own **`cost_eur` is 0**: the gateway's energy cost is derived from a mapping's energy
  and price-per-kWh, which a vendor target does not have. The vendor-side cost is a separate, read-time figure
  priced from the price table (§5.6).
- **No ChatGPT subscription.** The subscription backend (`chatgpt.com/backend-api/codex`) has no Decisions
  endpoint, so a subscription account is never a candidate and the seed catalog gives it no decision model. This
  follows what OpenAI's own Codex client does: it calls `https://api.openai.com/v1/decisions` with an **API key
  only**, and a ChatGPT login carries no api key (`openai/codex` at `d2f76324`,
  `codex-rs/ext/guardian-v2/src/async_scorer/decisions.rs` and `codex-rs/login/src/auth/manager.rs`). A
  subscription account answers decision requests only by **emulation** on its chat model, when its owner and the
  token both opted in (*Subscription decision emulation*, below); without both it is never a candidate.
- **Upgrade note (live on upgrade).** No stored row changes, but the vendor decision route is live as soon as this
  version runs, for **every token that already has §11 access to an OpenAI api-key account carrying `gpt-6-luna`**,
  and that account is **billed** for what such a token sends. `gpt-6-luna` already passes the `gpt-*` chat heuristic,
  and every api-key refresh now adds the row. The only switches are `vendor_accounts_enabled` and the per-token §11
  policy (§7, §11); there is no decision-specific flag.
- **Not verified live** (§10): an OpenAI api-key account with `gpt-6-luna` through both endpoints, the official
  SDK against the vendor route, OpenAI's real error envelope on this endpoint, and whether the api-key
  `/v1/models` lists `gpt-6-luna` at all (the refresh keeps it either way, §6.3).

#### Subscription decision emulation

An OpenAI **subscription** account can answer both decision endpoints through its **chat model** when its owner and the
calling token have both opted in ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380), issue #380; the endpoint behaviour is
[Compatibility & Inference §3.10 item 13](compatibility-and-inference.md#310-openai-decisions) and §3.9 item 15). The answer is
an **emulation**: one structured-output Responses call that asks `gpt-6-luna` to estimate a probability for every option, never a native
decision read, and every answer says so.

- **Two opt-ins.** The account's `decision_emulation` (migration 120, default off) is set by the **owner alone** through
  `PUT /api/portal/vendor-accounts/{id}/decision-emulation` `{enabled}` (`SetVendorAccountDecisionEmulation`, the share-usage
  endpoint's gate: a co-manager or member `403 vendor_account.forbidden`, a stranger `404`), only on an OpenAI subscription account
  (`409 vendor_account.decision_emulation_unsupported` for any other), with its own narrow writer
  (`UpdateVendorAccountDecisionEmulation`; neither `CreateVendorAccount` nor `UpdateVendorAccount` writes it, so a new account starts off).
  It is not gated on the sharing switches; the management DTO carries `decision_emulation`, the member view reads `false`. The token's
  `decisions_emulation` (migration 120, default off, **ungated**) is set on a portal token's create and update and on a service token's
  create and update, and a run-as token carries it. The portal shows the account switch only to the owner of an OpenAI subscription account, with
  help text naming the uncalibrated values and the Terms caveat (§10).
- **Admission.** For a decision request `vendorAccountUsable` passes an OpenAI api-key account (*Api-key Decisions*) **or**
  `isVendorDecisionEmulationAccount(acc, token)`: an OpenAI subscription account with `decision_emulation` asked by a token with
  `decisions_emulation`. The check runs before any model row is read and before the OpenAI-subscription flavor guard (a decision request's
  coarse flavor is `decisions`, never `openai`), so with either opt-in off the account is skipped as before. The active-account check, the
  subscription switch (`vendor_subscriptions_enabled`), §11 per-token access and the prefix are unchanged.
- **Which models.** `routing.IsVendorDecisionEmulationModel(acc, m, token)`: that account test plus the row's **upstream** model in
  `routing.IsOpenAIDecisionModel` (today `gpt-6-luna`). Any other row fails closed. The resolver and the portal listings
  (`vendorModelServedFlavors`, which feeds `/v1/models`' `decisions` flavor, `GET /v1/systemone/models`, the decision flags and the
  preflight offering) share it, so the name is offered on the decision endpoints exactly to the tokens that would be routed to it.
- **The row has to come from the Codex catalog.** A subscription account serves emulation only when its discovered catalog lists
  `gpt-6-luna` (the live-confirmed Codex catalog does). The row is **neither seeded** (the subscription seed is `gpt-5` and `gpt-5-mini`, §10)
  **nor added by discovery** (`withOpenAIDecisionModelRows` is api-key only, §6.3), and the catalog hides every model newer than the configured
  `client_version` (§6.6), so a stale setting leaves the account with no candidate.
- **The target.** `withVendorDecisionEmulation(vendorSubscriptionOpenAITarget(...))`: the ordinary subscription target (ChatGPT backend,
  subscription auth) with `decisions` added to its `APIFlavors`, `DecisionsMode` and `SystemOneMode` both `routing.EndpointModeEmulate`
  (`"emulate"`, here a route value only: a vendor account has no stored mode), and `Target.DecisionEmulated`; `VendorDecisionModel` stays false.
  Self-hosted applications and runtime specs may store `emulate` as a decision mode instead, with the token's opt-in alone
  ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380) part 2, [Compatibility & Inference §3.10 item 14](compatibility-and-inference.md#310-openai-decisions)); nothing
  there touches a vendor account, and an emulating account and an emulating self-hosted mapping of one name are candidates of their own paths.
  A chat or Responses request for the same row builds the unchanged target, so `gpt-6-luna` stays a chat model of the account.
- **Account order, not a preference.** When an api-key account (native passthrough) and an emulating subscription account both serve the name
  for a token, the resolver's existing account order picks the first (`VendorAccountsForRouting`: own accounts, then shared ones, each in
  id order, §4.6; a vendor account group before either, §12.2), as for any name two accounts serve; nothing prefers the native
  route. A token that wants the native answer only leaves `decisions_emulation` off.
- **Groups, without failover.** A vendor account group (§12) may route a decision request to an emulating member, but the emulated route does
  not fail over: a limit error (429, 402) is answered as the chat path answers it, as `502 decisions.upstream_error`
  (`systemone.upstream_error`) since it unwraps to `provider.unavailable`, and the request itself is not retried. The member's usage is
  scraped and its cooldown set as on the failover paths (§12.4), so the next request goes to another member.
- **Usage.** The row carries the serving `AccountID`, `provider_path` `/responses`, the Responses tokens (cached included), cost 0 and
  `decision_emulated = true`; the response carries `X-OP-Decision-Emulated: chat`.
- **Not verified live** (§10): the Codex backend accepting `text.format` `json_schema` for `gpt-6-luna`, the shape of the answer text under
  it, and the token accounting.

### 4.3 Credential resolution at the edge

For a subscription target, `subscriptionAuthCtx` resolves (and refreshes, §3.4)
the OAuth bearer, attaches it plus the target's static `ExtraHeaders` (on an
Anthropic Messages passthrough, with the client's `anthropic-beta` merged into
them per request, §4.1), and — for OpenAI — the per-account `chatgpt-account-id`. The static headers are attached
even when no bearer is available, so an auth failure reads as an auth error
upstream rather than a missing API version. The api-key path is unchanged: its
sealed `APIToken` rides the vendor's own API-key header. The custom `x-api-key`
header (Anthropic) and `x-goog-api-key` (native Gemini, §4.5) are redacted in payload
capture: the provider's capture sink records the **outbound** request headers, so an
unlisted credential header would be stored in clear (a latent leak the feature
closed).

### 4.4 OpenAI-compatible vendors

Five vendor ids reach hosted providers that speak the OpenAI chat dialect with a
Bearer key: `xai` (x.ai, Grok), `openrouter`, `kilo` (the Kilo Gateway), `google`
(Gemini through Google's OpenAI-compatible shim) and `openai_compatible` (Custom:
any OpenAI-compatible endpoint the user addresses). They are ordinary per-user
vendor accounts, so ownership, the per-token opt-in (§11), the model prefix (§6.5),
the master flag (§7) and the authorization by share level (§8) apply unchanged, but they are
**presets over the one OpenAI client** rather than clients of their own
([ADR-052](../09-architecture-decisions.md#adr-052--openai-compatible-vendors-are-presets-over-one-openai-client-a-stored-root-url-plus-a-registry-derived-path-prefix)).

**The preset registry.** `internal/routing/vendor_presets.go` is a pure-data table
keyed by vendor id (`VendorPresetFor`, `IsPresetVendor`, `IsOpenAICompatibleVendor`,
`IsNativeGeminiVendor`, `OpenAIPathPrefixFor`). It lives in `routing` because the resolver needs the path
prefix and routing cannot import the portal; the portal reads the rest to compose
URLs, and `vendorauth` never sees a preset: it receives plain URL strings. A preset
carries its default root, its path prefix, how its key is validated, how a
discovered model id is rewritten, and its usage strategy (`UsageVia` with the
root-relative `UsagePath`, below; §5.2), and its **`Dialect`**: `""` for the
OpenAI wire served by the shared OpenAI-compatible client, `"gemini"` for the native
`generateContent` client (§4.5). The values (live-confirmed 2026-10-10,
VERIFY-LIVE, §10; the usage endpoints, checked on 2026-10-11, are
docs-derived or undocumented, §5.2):

| Vendor id | Default root (stored as `base_url`) | Path prefix | Key probe (§3.5) | Discovered id | Usage (`UsageVia` + `UsagePath`, §5.2) |
|---|---|---|---|---|---|
| `xai` | `https://api.x.ai` | `/v1` | `GET {base}/v1/models` | verbatim | none |
| `openrouter` | `https://openrouter.ai/api` | `/v1` | `GET {base}/v1/key` | verbatim | `openrouter_key`, `GET {base}/v1/key` |
| `kilo` | `https://api.kilo.ai/api` | `/gateway` | none (`unverifiable`) | verbatim | `kilo_balance`, `GET {base}/profile/balance` (best effort) |
| `google` | `https://generativelanguage.googleapis.com` | `/v1beta/openai` | `GET {base}/v1beta/openai/models` | a leading `models/` is stripped | none |
| `google_native` (`Dialect` `gemini`; §4.5) | `https://generativelanguage.googleapis.com` | `/v1beta` (discovery and the key probe only: the client owns its request paths) | `GET {base}/v1beta/models` with `x-goog-api-key` | a leading `models/` is stripped; only `generateContent` models are kept | none |
| `openai_compatible` | none: the user supplies it | `/v1` | `GET {base}/v1/models` | verbatim | none |

**One registry, three predicates.** The registry holds both preset families, so its
membership test is split by what a caller means. `IsPresetVendor` is true for every
preset account and carries the **account** semantics shared by both families: api-key
only, a configurable immutable root, fail-closed on an empty root, a best-effort
discovery at create and an empty static seed. `IsOpenAICompatibleVendor` is
`IsPresetVendor` with an empty `Dialect` and selects the OpenAI-wire resolver branch
and the OpenAI-compatible discovery and key probe. `IsNativeGeminiVendor`
(`Dialect == "gemini"`) is tested **first** in the resolver, discovery and
validation, so a native account never takes an OpenAI-wire branch. The two Google
presets share a default root but are separate accounts (§4.5).

So x.ai serves chat at `https://api.x.ai/v1/chat/completions`, OpenRouter at
`https://openrouter.ai/api/v1/chat/completions`, Kilo at
`https://api.kilo.ai/api/gateway/chat/completions` and Gemini at
`https://generativelanguage.googleapis.com/v1beta/openai/chat/completions`.

**The usage strategy.** `UsageVia` names how the stored api key can be used to ask
the provider for usage or credits (`openrouter_key`, `kilo_balance`; empty = the
provider offers no such query with an inference key: x.ai keeps its balance behind
a separate Management API with its own key, Gemini has no usage API at all, and
Custom has no standard endpoint). `UsagePath` is the **root-relative** suffix of
that request, composed as `TrimRight(base_url, "/") + UsagePath` by the portal, so
`vendorauth` receives a finished URL and stays free of any vendor root. It is
root-relative, and not relative to the path prefix, because Kilo's balance sits
under the host root and **outside** its `/gateway` prefix, while OpenRouter's
`/v1/key` is also expressible from the root and is the very URL its Test
connection probe asks. The registry is what says which api-key accounts have an
active usage pull (§5.2): the gate reads `UsageVia != ""`, it keeps no vendor
list of its own.

**The stored root.** `base_url` is the root without the prefix. At create the
service defaults it from the preset when it is empty (`openai_compatible` has no
default, so empty is `400 vendor_account.base_url_required`) and otherwise accepts
only an **https** URL with a host and no userinfo, query, fragment or space
(`400 vendor_account.base_url_invalid`); a trailing `/` is trimmed. So the stored
root is either the preset's default or an **owner-supplied** one: required for
Custom, an optional override for every named preset vendor (x.ai, OpenRouter, Kilo,
Google and `google_native`). Beyond the shape the host
is unrestricted, which is the owner-supplied base-URL trust model of
[Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances).
It is immutable: a different root means a new account. For `openai` and `anthropic`
a supplied `base_url` is ignored and the column stays `''`.

**Serving.** `vendorAccountTarget` has a branch for these vendors that builds a
`Target` with `Provider = vendor_openai` (the existing OpenAI-compatible client, so
no dispatch wiring changes), Bearer auth from the sealed key (`APITokenHeader`
empty), `Endpoint` = the stored root and `OpenAIPathPrefix` = the registry's prefix.
`Target.OpenAIPathPrefix` is the one new `Target` field: the client composes
`{Endpoint}{prefix}/chat/completions` and `{prefix}/models`, and the gateway's
usage-label path reads the same normalised value
(`Target.OpenAIPathPrefixOrDefault`, the single place the `/v1` default lives).
**Empty means `/v1`**, so every pre-existing caller (self-hosted AI servers, probe
targets, the OpenAI vendor target) is byte-identical to before. The served flavors
are `[openai, anthropic]` with zero endpoint modes, **translate only**: no
Responses or Messages passthrough, which are native to OpenAI and Anthropic. An
account with no stored root cannot arise through the API, but if one is read it
fails closed (no target; the request falls through) rather than routing to a URL
with no host.

**Credential check and models.** Test connection is per preset (§3.5) and model
discovery is `GET {base}{prefix}/models` (§6.1), both with the uniform fail-soft
classification. A new account has an empty catalog until discovery fills it
(§6.2).

**Deliberately out of scope.** Usage and credits are reported only for OpenRouter
(its key's limit, per key) and, best effort, Kilo (a balance); x.ai, Google, Google (native) and
Custom report none (§5.2), and the passive header scrape finds nothing for any of
them (§5.1); Gemini-only features do not exist on the shim, which carries only what
OpenAI's chat completions do (the native dialect, §4.5, is the separate
`google_native` account); and the subscription/OAuth path does not exist for them
(§2).

### 4.5 Native Google Gemini

The vendor id `google_native` reaches Gemini through Google's own `generateContent`
wire rather than the OpenAI shim of §4.4
([ADR-054](../09-architecture-decisions.md#adr-054--native-google-gemini-dialect-its-own-vendor-id-and-provider-kind-selected-by-the-preset-dialect-field-over-a-leaf-translation-package)).
It is an ordinary per-user vendor account (ownership, the per-token opt-in §11, the
model prefix §6.5, the master flag §7, authorization by share level §8 all apply) and a preset
of the same registry, so it is api-key only and carries an immutable stored root
(default `https://generativelanguage.googleapis.com`, https only, an optional owner
override under the same trust model as §4.4). It differs from the shim `google`
account in three ways: its `Dialect` is `gemini`, its provider kind is
`vendor_gemini`, and its client is a native one.

**Selection, with no migration.** The two Google accounts are told apart by vendor
id alone. `vendor_accounts.vendor` is free text with no check constraint, so adding
`google_native` changes no schema: an owner may hold a shim and a native account at
once, and rolling back is deleting the native account. Both register the same model
names when they discover, so the name-collision rule of §11.3 applies (the first
account by id wins at resolve time), and the advice is a distinct `model_prefix` on
one of them (§6.5).

**Serving.** `vendorAccountTarget` builds the target in an `IsNativeGeminiVendor`
branch that comes **before** the generic OpenAI-compatible one: `Provider =
vendor_gemini`, `Endpoint` = the stored root, `APITokenHeader = x-goog-api-key` and no
`OpenAIPathPrefix` (the client composes its own paths, and `OpenAIPathPrefixFor`
answers empty for a native preset). The served flavors are `[openai, anthropic]` with
both endpoint modes zero, **translate only** (the matrix in §4). A stored account
with no root fails closed through `IsPresetVendor`, like an OpenAI-compatible one.

**The client** (`internal/provider/gemini.go`, `GeminiClient`) implements `Client`,
`StreamingClient` and `NativeProxyClient`; like the Anthropic client it implements no
`ModelLister` or `Prober`, because vendor discovery lives in the portal (§6).

- **Paths.** `POST {root}/v1beta/models/{model}:generateContent`, and
  `:streamGenerateContent?alt=sse` for a stream. The model is taken from the
  target's `ProviderModel` (a leading `models/`, the listing's form, is stripped) and
  path-escaped; the request body carries no model and no stream flag.
- **Auth.** The sealed key is sent only as the `x-goog-api-key` header, never as the
  `?key=` query parameter (which would put it in URLs and logs).
- **No redirects.** On both the translate and the passthrough path the client does not
  follow a redirect: `net/http` drops `Authorization` but not a custom credential header
  when a redirect leaves the host, and the root is owner-supplied. A 3xx is returned as
  the upstream's answer.
- **Timeouts and errors.** `Complete` applies the target timeout; `CompleteStream`
  applies none (the gateway's idle watchdog governs a stalled stream, as for every
  client). A context deadline is `provider.timeout`, a transport failure
  `provider.unavailable`, and a non-2xx status the usual status mapping **with a bounded
  snippet of the upstream body**, so a 400 `INVALID_ARGUMENT` explains itself.
- **Streaming.** Gemini's SSE carries only `data:` frames (no `[DONE]`), each a whole
  response chunk. The stream is complete only when a chunk reports a finish reason;
  the last (cumulative) `usageMetadata` is the answer's usage; whole function calls are
  buffered and emitted before the terminal event; and a mid-stream `{"error":...}` frame
  or an end of stream with no finish reason is `provider.unavailable`, so a cut-off
  stream is never reported as a completed one.
- **Capture.** `x-goog-api-key` is in the capture-redaction allowlist (§4.3), and the
  usage-row path label of a `vendor_gemini` target is the fixed string
  `/v1beta/models/*:generateContent`, because the label function takes no model.

**Translation** is `internal/geminiwire`, a leaf package that imports only
`internal/inference` (pinned by the architecture tests,
[Architecture Tests](architecture-tests.md)). It holds the Gemini wire structs and the
converters, outbound (`RenderRequest`, `ParseResponse`, `ParseStreamChunk`) now and
inbound (`ParseRequest`, `RenderResponse`, `RenderStreamChunk`) reserved for #204, so
both directions share one package. The rules, at the neutral model's expressiveness:

| Neutral | Gemini |
|---|---|
| `system` / `developer` messages | joined with a blank line into `systemInstruction` (text only) |
| `user` / `assistant` turns | `user` / `model` contents; consecutive same-role turns merge, empty ones drop |
| `tool` message | a `user` turn of `functionResponse` parts (parallel results merge); a non-object result is wrapped as `{"result": text}` |
| image data URI / http(s) URL | `inlineData` / `fileData` (an external URL is VERIFY-LIVE); other media is dropped |
| `Tool` | `functionDeclarations[].parametersJsonSchema` (a bare object schema when there are none) |
| `tool_choice` | `functionCallingConfig`: auto is `AUTO`, none `NONE`, required `ANY`, a named function `ANY` with `allowedFunctionNames` |
| `temperature`, `max_tokens`, `stop` | `generationConfig` `temperature`, `maxOutputTokens`, `stopSequences` |
| `reasoning_effort` | `thinkingConfig` with thoughts included: a `thinkingBudget` for the 2.5 family (low 1024, medium 8192, high 24576), a `thinkingLevel` for `gemini-3`, the family sniffed from the model name |
| response `thought` parts / text parts / `functionCall` parts | reasoning / text / tool calls (arguments as compact JSON, `{}` when absent) |
| `finishReason` | `MAX_TOKENS` is `length`; safety-class reasons (`SAFETY`, `RECITATION`, `BLOCKLIST`, `PROHIBITED_CONTENT`, `SPII`, `LANGUAGE`, `IMAGE_*`) are `content_filter`; anything else is `stop`, or `tool_calls` when a call is present |
| a prompt-blocked reply (HTTP 200, no candidates, a `promptFeedback.blockReason`) | an empty answer with `content_filter`; the parser never indexes `candidates[0]` unconditionally |
| `usageMetadata` | input = `promptTokenCount` (includes the cache), cached = `cachedContentTokenCount`, output = candidates plus `thoughtsTokenCount`, total as reported |

**Function name and `thoughtSignature` via the tool-call id.** The neutral model has no
slot for either, yet Gemini keys a `functionResponse` by function **name** and, on
Gemini 3, rejects a function-calling turn whose `thoughtSignature` is not echoed back.
Every dialect echoes a tool-call id verbatim, so the parser puts both into
`ToolCall.ID` as `gcw1:` plus the base64url of a small JSON object (`n` the name, `s` the
signature, `x` a per-response call index — omitted when 0 — that keeps parallel same-name
calls distinct for a strict downstream client; it is ignored on decode and never sent to
Gemini), and the renderer decodes it on the next turn to restore the model turn's
`thoughtSignature` and the `functionResponse` name. A malformed or `null` payload does
not decode. An id minted elsewhere (history from another provider) falls back to the
name of an **earlier** assistant call with that id and carries no signature (what
Gemini 3 does with a signature-less history is VERIFY-LIVE, §10). Only a function-call
part's signature is carried.

**Discovery and validation** are the portal's, through `vendorauth` (§6.1, §3.5):
`DiscoverGeminiModels` pages `GET {base}/v1beta/models` and `ValidateGeminiAPIKey`
probes the same URL, both with `x-goog-api-key`. The preset has no usage strategy:
Gemini has no usage API, so a `google_native` account reports no usage (§5.2).

**Scope.** Translate-only. Lossless passthrough of Gemini's own wire, the inbound
Gemini endpoint where a Gemini-shaped client connects, is #204 and reuses
`geminiwire` and the client's `ProxyNative`. Broad translate fidelity, meaning the
features the neutral model cannot carry (structured output, safety settings, non-image
media, fine thinking control), is #208.

### 4.6 Routing to a shared account: the pure grant

A shared account reaches other principals through **one grant**,
`VendorAccountsForRouting(principal)`
(`internal/portal/service_vendor_sharing_grant.go`), which the resolver, the model
listings and the save-time check of a token's opt-in all use, and whose shared arm the
member read and the list's member rows reuse (`isMemberOfSharedVendorAccount` is its
single-account form), so what is advertised is what is routable. `internal/routing` cannot import `portal`, so the
resolver reaches it through the `VendorAccountEnumerator` seam
(`Resolver.SetVendorAccountEnumerator`), the way it reaches `ProvisioningGate`, with
the **opposite** nil meaning (below).

**Two enumerators, two purposes.**

| Enumerator | Set | Used for |
|---|---|---|
| `VendorAccountsForRouting` (the routing enumerator) | the principal's **own** accounts (every level, id order) **then** the accounts that are live `shared` or `full` **and** linked to a resource group the principal is provisioned into (id order) | routing (`resolveVendorAccount`), the model listings and dashboard rows and the opt-in's save-time check: **parity-bound** (the member read applies the same shared-arm predicate to one account) |
| the **management union** (`ListVendorAccounts`) | own ∪ the accounts the principal **manages** (`VendorAccountsByAdminGroups` of the groups it manages vendor accounts through, live `shared`/`full`) ∪ the accounts it can **route to as a member**, each listed once in the first arm that holds it | the Anbieter page only, **never routing**. A CM sees an account it manages without being provisioned into it, and a member every account it can route to, a non-active one included, so it sees why it cannot use it |

**The grant is pure, not the server rule.** An account is available to a principal iff
it is **owned**, or it is (a) `shared` or `full` by its *effective* level (the stored
level while the sharing master switch is on, `none` while it is off), **read live from
the row in the same call**, AND (b) linked to a resource group the principal is
**provisioned into** (`provisionedRGsForPrincipal`: a user matches its user, user-group
and admin-group provisions, only `member` state counting so an invitation never grants;
a service matches only a **direct** `ProvisionKindService` provision, since a service is
in no group). Link existence is necessary, never sufficient: a `none` account with a
surviving link, a paused account and an account lowered a moment ago grant nothing. A
subscription account additionally needs `vendor_subscription_sharing_enabled` (link
creation does not look at that switch, so this is the one place it bites on an
existing link). A `disabled` **resource group** still grants its linked accounts,
exactly as it does for `AllowedServerIDs`: the grant reads links and provisions, not
the group's status.

> **This deliberately diverges from AI servers.** The server gate (`AllowedServerIDs`)
> is opt-in by default: a server in no provisioned resource group is available to
> **everyone** (`allowed[id] || !restricted[id]`), and in that default mode it **fails
> open** on a store error (it leans deny only under `resource_provisioning_enforce`).
> Copying that for a credential would hand every user the owner's key. The
> vendor grant reads neither `resource_provisioning_enforce` nor an open-pool branch: a
> shared account in no group, or in a group nobody is provisioned into, is usable **only
> by its owner**.

**One fail direction.** The owner's own accounts are **always** returned; only the
**shared arm** fails closed. A store error while computing the shared candidates denies
them and still returns the own accounts with no error (logged at Warn), so routing and
the listing agree even in the error window, unlike `AllowedServerIDs` in its default mode; only a failure to
read the principal's *own* accounts is reported, and the resolver then fails the request
as it always has. With the sharing master switch off the shared arm is empty and is not
even computed.

**An unwired seam is owner-only.** A nil enumerator falls back to
`VendorAccountsByOwner(token.UserID)`, the principal's own accounts only, **never
allow-all** (contrast `ProvisioningGate`, whose nil is allow-all): an unwired grant must
fail closed. The gateway installs the adapter only when a real `portal.API` exists, as a
genuinely nil seam otherwise, never a non-nil adapter around a nil api.

**Eligibility.** The vendor branch asks the grant only for a principal with an
identity: `token.UserID != "" || (token.IsService() && token.ServiceID != "")`, which
the resolver (`vendorPrincipalEligible`) and the listing (`vendorListingPrincipal`)
keep identical. A principal with neither is denied before any enumerator is consulted,
and so is a service token whose id is blank. A service owns no account and reaches a
shared one only through the grant.

**Vendor account groups sit in front of this.** A token that uses a group reaches the
group's members **through the group** even when the policy does not name a shared member
individually; the grant still applies, so the group never widens reach and a member the
principal lost access to drops out of the group at the next resolve (§12.3).

**Precedence and parity.** The own block comes first, so the owner's own account wins a
same-name or same-prefix collision; among shared accounts the first active one by id
wins. The resolver chooses per **(name, dialect)**, not per name: an account that does
not serve the requested dialect (an OpenAI subscription for the anthropic dialect) is
skipped and the request falls through to the next account serving the name. So the
listing advertises a name under the **union** of the dialects its eligible accounts
serve it on, each backed by its precedence winner (§6.7): a name is advertised on
exactly the dialects it is routable on.

**Dispatch is unchanged and owner-agnostic.** It trusts `Target.VendorAccountID`; the
sealed credential opens only at the dispatch edge, so a borrower never sees it, and the
resolver is the single routing-time gate.

**Reach is not use, and management is not usage.** The grant decides which accounts a
principal can *reach*; a token still *uses* only the accounts its policy names (§11),
and for a shared account always by name. A CM who is not provisioned into a containing
group can read and operate the account but cannot route through it: to *use* it a CM
must be provisioned and opted in, like anyone.

**Cost.** The enumerator runs on every routed request that reaches the vendor branch,
before the token's policy is consulted. The sharing switches it asks for are **not** a
per-request settings read: `portal.Service` serves them from a 5 s invalidatable cache,
one settings read per window for both (§7), so with sharing off the enumerator costs the
principal's own-accounts read and nothing else. With sharing on the shared arm adds its
structural reads (provisioned groups, links, one account read per candidate), uncached on
purpose so the grant stays live; see [Risks
§11.1](../11-risks-and-technical-debt.md#111-operational-risks).

### 4.7 Usage-selection lists

Usage editors load `GET /api/portal/vendor-accounts/usable`, implemented by
`ListUsableVendorAccounts` (`internal/portal/service_vendor_options.go`), rather
than the management union. This applies to personal API-token and chat-session
policies, provider-group members and service-token policies. Managing an account
alone does not make it an option.

Without a `service_id` query the selected identity is the caller's owning user,
independently of its current token policy or elevated scopes. With `service_id`,
the method first applies the service's **token-management** object gate
(`authorizeServiceTokens`, including token delegates), then uses that service's
identity. A manager's personal reach never supplies the service's options. An
unknown, empty or unauthorized service ID has the same `404 service.not_found` response.

The account set is `VendorAccountsForRouting` filtered to active accounts and,
for subscriptions, the enabled subscriptions switch. The grant still controls
resource-group provisioning and both sharing switches. Usage thresholds,
cooldowns, model coverage and the policy being edited do not narrow the options:
they are runtime conditions or the very policy the editor is choosing.

Each option uses the existing minimal, credential-free member DTO; `is_owner`
reflects the selected identity (always false for a service), and `shared_by` is
empty for its owner. Management-only metadata is withheld even when the caller
could read a wider view. Ordering follows the grant (own IDs, then shared IDs).
An empty set is `{data: []}`. The optional `unavailable_account_ids` lists only
still-granted accounts excluded by inactive status or the subscriptions switch.
These IDs are not new choices: editors retain their previously saved policy
entries so a temporary pause cannot erase access when another choice is edited.
Deleted accounts and revoked grants are absent from both sets. Personal-token
updates omit an unchanged provider policy, as service tokens and chat settings
already do; deliberate policy edits may prune deleted or revoked entries.
Read errors never cause a fallback to the management union; the grant's existing shared-arm fail-closed behavior also applies here.
The save-time and routing checks remain necessary when permissions change after
the editor fetched its options. The general Anbieter management list remains
unchanged and can still show accounts the viewer may manage but cannot use.

## 5. Usage & limits

Neither OpenAI nor Anthropic exposes an absolute cap on its **rate-limit windows**,
so those are shown as **percentages and reset times only**. The absolute figures
are the **spend-control credit allowance** of a Codex *Business* (workspace) plan,
whose quota is a number of credits rather than a window, and an **OpenRouter key's
USD limit**: the panel shows each as "used / limit" with its unit (§5.2, §5.4). Everything
lives in one per-account snapshot (`vendor_account_usage`) filled by best-effort
writers: a **passive header scrape** on every served request (§5.1) and an
**active pull** from the vendor's usage endpoint for an OpenAI subscription or for
an OpenRouter or Kilo api key: on its own when the account's usage view is opened
or refreshed, and as the last step of a models refresh, a connect or an
OpenAI-compatible create (§5.2). The two writers of an OpenAI or Anthropic
subscription write through the same **merge rule** (§5.3), so neither can blank
what the other learned; an OpenRouter or Kilo account has the pull as its only
writer and stores what it fetched, without a merge (§5.2).

### 5.1 Passive header scraping

At the single `recordUsage` choke point (`internal/gateway/inference_complete.go`),
when the served target is a vendor account, the gateway scrapes the vendor's
**rate-limit response headers** — which it already has in hand, so no extra
request is made — and writes the per-account snapshot. The scrape is **entirely
best-effort**: it never faults the inference request, logs the account id (and,
on a store read or write failure, that store error) at Debug — never a header
value or a token — and never writes an all-unknown snapshot (a
response that carries none of the recognized headers leaves the stored snapshot
alone). What it does parse is merged over the stored row (§5.3).

| Vendor | Headers (lowercased; VERIFY-LIVE) | Normalization |
|---|---|---|
| Anthropic subscription | `anthropic-ratelimit-unified-5h-utilization`, `-7d-utilization`, `-5h-reset`, `-7d-reset`, `-reset`, `anthropic-ratelimit-unified-representative-claim` | A 0..1 utilization **fraction** → ×100 percent; each window takes its own `-5h-reset` / `-7d-reset`. The top-level `-reset` belongs to the representative claim, so it fills only a window whose own reset is absent and only the one the claim names (`five_hour` → five-hour, `seven_day` → weekly); with no claim it is ignored. |
| OpenAI subscription | `x-codex-primary-used-percent` + `x-codex-primary-reset-at` (five-hour), `x-codex-secondary-used-percent` + `x-codex-secondary-reset-at` (weekly), `x-codex-credits-balance` | A 0..100 **percent** used as-is; the credit balance is an opaque string. |

Parsing is **tolerant**: a missing/non-numeric value leaves the window at its
unknown sentinel (`-1` percent, nil reset), never a fabricated `0`; a scaled
percent is clamped to `≤ 100`. The scrape knows **nothing about spend control or
the credit state** (the response headers never carry them): it builds its snapshot
with `SpendUsedPct = -1` and no spend strings, so the merge (§5.3) keeps whatever
the active pull stored.

**OpenAI-compatible accounts (§4.4) are never scraped.** They are `vendor_openai`
targets, so the scrape runs on their responses, but it looks only for the Codex
`x-codex-*` headers, which these providers do not send: it finds none and writes
nothing. A native Gemini account (§4.5) is a `vendor_gemini` target: the scrape runs
for it too (it runs for any vendor target), but it has no recognized rate-limit
headers for that provider kind and writes nothing, the same empty outcome. Their
snapshot is therefore written by the active pull alone (§5.2) for OpenRouter and
Kilo, and stays empty (unknown, never a fabricated `0`) for x.ai, Google,
`google_native` and Custom, which have no usage query with an inference key.

### 5.2 Active pull (OpenAI subscription, OpenRouter and Kilo api keys)

The headers arrive only with a served request, so a ChatGPT subscription that has
not been used lately shows no windows, or old ones. For that account kind the
gateway can also **ask** the vendor, and for an OpenRouter or Kilo `api_key`
account, whose responses never carry usage headers at all, the pull is the only way
to learn anything (the api-key pull, below). An Anthropic **subscription** has one too since the vendor account groups (§12.5, VERIFY-LIVE),
because a group must learn a member's reset time without waiting for a served request. An
OpenAI `api_key` account (a platform account has no subscription window to report), an
Anthropic `api_key` account and the x.ai, Google, Google (native) and Custom accounts have no
such endpoint; for them the header scrape stays the only source.

| Credential | Request | Provenance |
|---|---|---|
| OpenAI **subscription** | `GET https://chatgpt.com/backend-api/wham/usage` with `Authorization: Bearer`, `ChatGPT-Account-Id` (left out when the account id is unknown) and `User-Agent: codex-cli`; no query, no body | reverse-engineered from the open-source Codex client, **VERIFY-LIVE** — the **Business** body below is the first sample confirmed against a live account; the `rate_limit` window shape of the other plans is still unconfirmed |
| Anthropic **subscription** | `GET https://api.anthropic.com/api/oauth/usage` with `Authorization: Bearer` (the subscription's OAuth access token), `anthropic-beta: oauth-2025-04-20` and `User-Agent: claude-cli/2.1.0 (external, cli)`; no query, no body | the endpoint the Claude Code CLI's `/usage` reads, community-documented only and **never confirmed against a real account** by this project, **VERIFY-LIVE** (`AnthropicOAuthUsageURL` and `AnthropicUsageUserAgent` in `constants.go`), ToS-restricted like the whole subscription path (§10) |

The OpenAI fetcher is `vendorauth.FetchOpenAISubscriptionUsage` (`internal/vendorauth/usage.go`),
built like the discovery fetchers (§6): one GET, **no error return**, only a
snapshot and a status, `ok` or `unverifiable`. The URL and the `User-Agent` live in
`constants.go` beside the other VERIFY-LIVE constants. The Anthropic fetcher,
`vendorauth.FetchAnthropicSubscriptionUsage` (`internal/vendorauth/anthropic_usage.go`),
differs in one way: it **has an error return**, because the group pull must tell a
rate-limited endpoint (the typed `ErrUsageRateLimited`, HTTP 429, answered by backing off,
§12.5) from any other miss. It maps `five_hour` to the five-hour window and `seven_day` to
the weekly one (each `utilization` 0..100, clamped, and `resets_at` as RFC 3339); a window
that is `null` or absent (a weekly-only plan has no `five_hour`) stays unknown (`-1`, no
reset), and a body from which neither window could be read is an error, so an empty
snapshot is never stored as a success. Redirects are not followed and no error text carries a
token or vendor text. The snapshot is the same shape the OpenAI pull returns, written
through the merge rule (§5.3), so the passive scrape and the pull cooperate.

**Three quota shapes.** The body carries a plan's quota in one of three shapes, and
the fetcher reads each independently (a body may carry more than one, and a plan
reports `null` for the shapes it does not use):

| Shape | Body fields | Snapshot fields | Plans |
|---|---|---|---|
| Rate-limit windows | `rate_limit.primary_window` → the five-hour window and `rate_limit.secondary_window` → the weekly one; each `used_percent` and `reset_at` (an absolute unix time in seconds) | `five_hour_pct` / `five_hour_reset_at`, `weekly_pct` / `weekly_reset_at` | Plus / Pro style plans (reverse-engineered, not live-confirmed) |
| Spend-control credits | `spend_control.individual_limit`: `unit`, `limit`, `used`, `remaining` (JSON **strings**), `used_percent` (number), `reset_at` (unix seconds) | `spend_unit`, `spend_limit`, `spend_used`, `spend_remaining`, `spend_used_pct`, `spend_reset_at` | Business / workspace plans (**live-confirmed**, one sample) |
| Credit balance | `credits.balance` (a nullable string) | `credit_balance` | plans that report one |

The `credits.unlimited` and `credits.has_credits` flags are read on top of these
and collapse into one `credit_status` (below).

The first live sample, from a **Business** plan, reads as follows (PII and the exact
usage figures replaced by placeholders; the types and the shape are the real
ones). `rate_limit` and `credits.balance` are both `null`, so a fetcher that read
only those two shapes found nothing to store and the panel stayed empty (#195):

```json
{
  "plan_type": "business",
  "rate_limit": null,
  "credits": {
    "has_credits": true, "unlimited": false, "overage_limit_reached": false,
    "balance": null
  },
  "spend_control": {
    "reached": false,
    "individual_limit": {
      "source": "group_based_spend_controls", "unit": "credit",
      "limit": "<limit>", "used": "<used>", "remaining": "<remaining>",
      "used_percent": 1, "remaining_percent": 99,
      "reset_after_seconds": 1938953, "reset_at": 1793491200
    }
  }
}
```

(Further keys of the real body, among them `user_id`, `account_id`, `email`,
`model_usage`, `code_review_rate_limit` and `promo`, are ignored and omitted here.)

**The credit status.** The two flags collapse into one store-friendly, unknown-aware
column, `credit_status`, by priority: `"unlimited"` when `credits.unlimited` is
`true`; else `"has_credits"` when `credits.has_credits` is `true`; else `"none"` when
`has_credits` is `false`; else `""` (unknown: no `credits` object, or both flags
absent, `null` or not booleans). Each flag is read on its own, so a malformed one
never hides the other. `overage_limit_reached`, `spend_control.reached` and the
`source`, `remaining_percent` and `reset_after_seconds` fields are **not read**.

Parsing is as tolerant as the scrape's, and for the same reason: a percent
(window or spend) is clamped to `≤ 100` and a negative one is unknown; an absent,
null or `0` reset is unknown; a balance is kept as the string the vendor wrote (a
JSON number is coerced to its literal, one longer than 64 bytes is unknown); the
spend-control strings (`unit`, `limit`, `used`, `remaining`) are trimmed and kept
**verbatim, never parsed to a number**, so the unit and the exact digits survive
(longer than 64 bytes, blank, or a JSON number where a string is expected is
unknown); a field of the wrong type is skipped without sinking its siblings. The
verdict is `ok` only when **at least one** field could be read: a window percent
or reset, a balance, a spend percent, reset, limit or used amount, or a credit
status (a spend `unit` or `remaining` alone does not count). Every other answer —
any non-2xx (a 401 included: it is no verdict on the credential, and only the
dispatch moves an account to `needs_reconnect`), a redirect (never followed), a
timeout, a transport failure, a body that is not JSON, or JSON that carries none of
the fields — is `unverifiable`,
and an empty answer is deliberately not "OK, nothing known", for the reason given
for discovery (§6.3): it must not be able to wipe a stored snapshot. The response
is capped at the same 8 MiB as a discovery fetch (§6.4).

**When it runs.** There are **two pulls**, one per credential kind, sharing one
store tail: `fetchVendorUsage` for an OpenAI or Anthropic subscription (the fetch with its
token set, then the merge over the stored row and the store write) and
`fetchCompatibleVendorUsage` for an OpenRouter or Kilo api key (the fetch with the
opened key, then the store write of the snapshot as fetched, no merge; see the
api-key pull below). Both are fail-soft and both have the same two callers.
Nothing else triggers them but the owner's opt-in **traffic-coupled pull** (§5.5): there
is no timer, no background job and no startup step.

1. **As the last, best-effort step of `RefreshVendorAccountModels`** (§6), so it
   runs wherever that does: on the explicit `POST .../models/refresh` ("Modelle
   aktualisieren"), at the end of every OpenAI-subscription connect and at the
   create of an OpenAI-compatible account with its key (§6.2), both of which call
   the same function. The create-time pull therefore only exists for an OpenRouter
   or Kilo account created **with** a key.
2. **On its own, through the dedicated usage refresh** (§5.5), which is what the
   usage panel calls when its account's detail view is opened and when its refresh
   button is pressed. It is the only caller that does not also run the model
   discovery.

Both callers record the attempt as the account's **last active pull** (§5.5) when
the vendor was reached, so the on-view refresh does not ask the vendor again right
after a models refresh or a connect. The models-refresh step itself ignores the
lazy TTL: it pulls on every models refresh, the way the OpenAI subscription's
always has. The passive scrape (§5.1) is **not** a pull and records nothing.

As the models-refresh step the pull behaves as follows:

- It reuses the **token set the model discovery already opened** and, if it had
  expired, renewed through the gateway's locked refresher (§6.3). `fetchVendorUsage`
  never opens, renews or refreshes a token itself, and a token that could not be
  renewed means no pull. (The dedicated refresh opens and renews the token set
  itself, through the same helper the model discovery uses, before it calls
  `fetchVendorUsage`.)
- It runs only when the refresh itself did not fail with an error, and **also when
  the model list was unusable** (the refresh then reads `unverifiable` and keeps
  the models): the usage endpoint is a separate request that may well succeed.
- It runs **after** the model rows are written, so a slow usage endpoint can never
  starve the model write of the connect-time bound.
- It is purely additive: it cannot change the refresh's result, its account view or
  its error, the pull itself never changes the account's status, and it logs only
  the account id (and, on a store read or write failure, that store error) at
  Debug — never the token, the ChatGPT account id or any vendor text.

**Time budget.** The explicit models refresh makes up to **two** vendor requests,
each bounded by the discovery client's 10 seconds (the model list, then usage), so
it can take about 20 seconds against the server's 30 second write timeout, for an
OpenRouter or Kilo api key as for an OpenAI subscription. The dedicated usage
refresh makes at most one (plus a token renewal when the token had expired). The
connect flows and the OpenAI-compatible create stay inside their single 5 second
budget (§6.2), which the usage pull **shares** with the token renewal, the model
list and the model write: behind a slow model list the budget is spent and the
pull degrades to `unverifiable`, leaving the snapshot as it was. That is
acceptable for an advisory number, and the next refresh or view fills it in.

#### The api-key pull: OpenRouter and Kilo

An OpenRouter or Kilo `api_key` account is asked with the key the account already
stores; no second credential is involved
([ADR-053](../09-architecture-decisions.md#adr-053--usagecredits-for-api-key-vendor-accounts-a-per-preset-usage-strategy-over-the-existing-oauth-only-pull-path)).
The portal composes the URL from the account's `base_url` and the preset's
`UsagePath` (§4.4), `routing.VendorPresetFor` supplies the strategy, and the
fetcher in `internal/vendorauth/compatible_usage.go` (one per strategy, with the
same no-error-return, `ok` / `unverifiable` shape as the ChatGPT fetch) takes the
finished URL and the key as a `Bearer` token. The key is never logged or returned
and a transport error's text is dropped.

| Provider | Request | Maps to | Provenance |
|---|---|---|---|
| OpenRouter (`openrouter_key`) | `GET {base}/v1/key` (`https://openrouter.ai/api/v1/key`) with `Authorization: Bearer`; the same URL its Test connection probe asks | a **capped** key (`data.limit` a number): `spend_unit` `USD`, `spend_limit`, `spend_remaining`, `spend_used` (limit minus remaining, never below 0), `spend_used_pct` (0..100, only for a positive limit) and `credit_status` (`has_credits` while the remaining amount is above 0, else `none`; unknown when `limit_remaining` is absent). An **unlimited** key (`data.limit` an explicit `null`): `credit_status = unlimited` and every spend field left empty, so the panel reads "Unlimited" | **REVERSE-ENGINEERED / VERIFY-LIVE**: the shape is derived from OpenRouter's documentation, no live key was available |
| Kilo (`kilo_balance`) | `GET {base}/profile/balance` (`https://api.kilo.ai/api/profile/balance`, under the **root**, not under `/gateway`) with `Authorization: Bearer` | `credit_balance` (the balance as a plain decimal) and `credit_status` (`has_credits` while above 0, else `none`); `spend_unit` stays empty because the unit is not documented and is not asserted | **Best effort, undocumented**: the endpoint is read off Kilo's own client, which calls it with an OAuth access token, and it is **unconfirmed** that the api-key type the gateway stores is accepted at all |

Three things are worth knowing about what these figures mean.

- **OpenRouter reports the KEY, not the account.** `/v1/key` answers the limit and
  usage of the one key the gateway holds, in USD. It is not an account balance
  (that needs a management key, which the gateway never asks for), so
  `credit_balance` stays empty. A key without a cap is shown as "Unlimited"; the
  all-time `usage` figure the body also carries is deliberately not shown beside
  it, since it would read as a period figure. The richer OpenRouter fields
  (`usage_daily`, `usage_weekly`, `usage_monthly`, the free-tier counters, BYOK)
  have no home in the snapshot and are not stored (deferred, they would need new
  columns).
- **Kilo degrades quietly.** A 401, 403 or 404, a redirect, a body without a
  numeric `balance`, or a balance that is not a plausible number is
  `unverifiable`: the panel keeps its empty-state line and nothing is raised. That
  is the expected outcome while the key type is unconfirmed, not a fault.
- **Money is a plain decimal string.** Amounts are rendered without exponent or
  float noise (rounded to six places), so the panel can reformat the used amount
  and show the limit verbatim.

**Stored as fetched, not merged.** Unlike a subscription's snapshot (§5.3), an
api-key account's usage row is **replaced** by what the pull learned. Its pull is
the row's only writer (the scrape writes nothing for these accounts, §5.1), so
the merge's "an unknown incoming field is no news" rule has nothing to protect,
and it would keep showing the old limit and spend of a key whose cap the owner has
since removed: a merge cannot express "now absent". A failed pull, on the other
hand, writes nothing: the last good snapshot stays, as for every other pull.

**What the gate and the request path do.** `hasActiveVendorUsagePull` is true for
an OpenAI or Anthropic subscription and for an `api_key` account whose preset names a
`UsageVia` (OpenRouter, Kilo); the native OpenAI and Anthropic api-key accounts are
not in the preset registry and stay false. The dedicated refresh (§5.5) branches
**before** the OAuth token step, which would answer "not connected" for an account
that has no token set. An api-key account with **no key set** answers
`unverifiable` ("no API key is set"); one whose stored key **cannot be opened**
answers the documented `409 vendor_account.credential_unreadable`, not
`unverifiable`, exactly as for a subscription's token set. In the trailing pull of
a models refresh an unreadable or missing key is simply skipped, the refresh
having already said so.

### 5.3 The merge rule

This rule governs the two writers of an **OpenAI or Anthropic subscription's**
snapshot, the scrape and the pull. An OpenRouter or Kilo api-key account's snapshot
has a single writer and does not use it: its pull stores what it fetched (§5.2).

`UpsertVendorAccountUsage` replaces the whole row, and each writer sees only part of
the picture: the OpenAI scrape carries the credit balance only when the response
does, and a pull may know the windows but not the balance. If a write simply
replaced the row, a partial reading would blank known values. So **every usage
write keeps each known field and never blanks a stored one**, not merely "never
replaces a good snapshot with an all-unknown one".
Both writers read the stored row and combine it with their reading through
`routing.MergeVendorAccountUsage(existing, incoming)`, a pure function. Per field the
result takes `incoming` when it **knows** the field and keeps `existing` otherwise:
a percent (`five_hour_pct`, `weekly_pct`, `spend_used_pct`) is known when it is
`≥ 0` (a real `0` is known, `-1` is not), a reset time (`five_hour_reset_at`,
`weekly_reset_at`, `spend_reset_at`) when non-nil, and each string (`credit_balance`,
`spend_unit`, `spend_limit`, `spend_used`, `spend_remaining`, `credit_status`) when
non-empty. A field no writer has ever seen stays unknown (`-1` / nil / `""`) and is
never turned into a fabricated `0`: with no stored row, the reading is written as
it is. A writer that has no spend data must therefore set `spend_used_pct` to `-1`,
not leave the zero value: `0` is a *known* 0 % and would overwrite a stored percent
(the scrape does so, §5.1). A stored row that cannot be read is
handled per writer, both best-effort: the scrape writes its own reading as it is,
the pull writes nothing.

Two consequences to know:

- `UpdatedAt` is the time of the **last write**, not a per-field freshness. A credit
  balance carried over a scrape that only reported the windows still shows the
  fresh `UpdatedAt`, so the panel's "updated" time says when the snapshot was last
  touched, not how old each number is.
- A field the vendor **stops reporting** is not cleared: the merge reads an unknown
  incoming field as "no news", never as "gone", so it keeps its last value. A
  Business account whose spend control disappears from the body keeps showing its
  last stored credits, with the fresh `UpdatedAt`.
- The read-merge-write takes **no per-account lock**, in either writer. Two that
  overlap (a scrape during a refresh) can each merge against a read that misses the
  other's newer write, and the later write wins. The worst case is one writer's
  fresh reading being lost to the other's slightly older one, which the next write
  repairs; a field that was already stored when both read is never blanked. This is
  accepted for a best-effort snapshot; closing it would need a store-level merge
  upsert.

### 5.4 Reading it, and what is deferred

The snapshot is exposed on both **read** endpoints, as `VendorAccountDTO.Usage`
(`omitempty`, so an account the gateway has no snapshot for omits it): the **detail**
read (`GET /api/portal/vendor-accounts/{id}`), which the account's usage panel reads,
and the **list** (`GET /api/portal/vendor-accounts`), whose `data[]` rows carry it so
the dashboard's usage section (below) gets every account's figures in one call. The
create, update and connect responses and the models refresh's `account` carry none.
The list reads the snapshot **once per row** and is **fail-soft** about it: a
snapshot that cannot be read leaves that row's `usage` out (a Debug log with the
account id) instead of failing the whole list, whereas the detail read still returns
the error. That is not a new N+1 shape: the list already reads each account's model
rows per row, so each account costs one more small primary-key read.
`VendorAccountUsageDTO` (and the frontend's `VendorAccountUsage` type) is the same on
both and carries, always on the wire, the three windows' `five_hour_pct`,
`five_hour_reset_at`, `weekly_pct`, `weekly_reset_at`, the raw `credit_balance`, the
spend-control and credit-state fields `spend_unit`, `spend_limit`, `spend_used`,
`spend_remaining` (the vendor's raw strings), `spend_used_pct` (`0..100`),
`spend_reset_at` and `credit_status` (`"unlimited"` | `"has_credits"` | `"none"`),
and `updated_at`. The unknown sentinels travel as they are stored: `-1` for a
percent, `null` for a reset, `""` for a string, so an account with no spend control
reads `""` / `-1` / `null` for all of the spend fields. They are stored in the
seven columns migration 84 adds to `vendor_account_usage`
([Data Model](../reference/data-model.md#external-vendor-accounts-anbieter)).

The detail view's usage panel **re-reads** the account after anything that may have
changed the snapshot behind its back, so a fresh pull shows without reloading the
page: a successful models refresh — whatever its `ok` / `unverifiable` answer, since
the pull may have changed the snapshot either way; a refresh that failed with an
error does not trigger it — and a usage refresh the gateway answered (§5.5), the
panel's own button or, when it really pulled (`ok`), its on-view call. The
spend-control figures change only through an active pull: the passive scrape never
carries them (§5.1), so a Business account's credits are as fresh as its last pull —
the on-view refresh (at most every five minutes while its view is opened), the
refresh button, a models refresh or a connect.

**What the panel shows.** The panel (`VendorAccountUsage` /
`VendorAccountUsagePanel`) is **availability-aware**: it shows only the limits the
vendor provides for the account, and it is **always there** for an account that can
have usage — an `api_key` account or a connected subscription (a never-connected
subscription has served nothing and gets no panel). The titled frame (the "Nutzung &
Limits" panel; English "Usage & limits") stays even when no row would be drawn, and
then holds one empty-state line (English: "No limits from the provider are known for
this account yet.") instead of vanishing, so the refresh button (below) stays
reachable; the line is held back only while the first read of the snapshot is still
in flight, and a failed read of the snapshot also leaves the frame with that line
rather than a toast. An
`api_key` account has no snapshot from the scrape, since its responses carry none of
the headers of §5.1: an OpenRouter or Kilo account gets one from the active pull
(§5.2), and the others (x.ai, Google, Google (native), Custom, a native OpenAI or Anthropic key)
show the empty-state line. (An Anthropic subscription's snapshot now also gets the group pull of §12.5.) A window the vendor did not
report (`-1`, never observed) has **no row at all** — it is hidden, not drawn as
"no data" and never as a real 0 % (a real `0` is a known value and is shown). The
rows are therefore a subset of: the five-hour window, the weekly window and one
credit row. The credit side is **one row, chosen by priority**:

| Snapshot | Row |
|---|---|
| spend control known (`spend_used_pct ≥ 0`, or a non-empty `spend_limit` or `spend_used`): a Business plan's credits, or an OpenRouter key's USD limit | "Credit-Kontingent" (English: "Credit allowance"): `<used> / <limit> <unit> (<pct> %)` with a progress bar and the reset line (`spend_reset_at`); the panel's intro text switches to its pulled-figures variant, which also applies to the two rows below |
| else `credit_status = "unlimited"` (an OpenRouter key without a cap, or an unlimited plan) | the same "Credit-Kontingent" label with the value "Unbegrenzt" (English: "Unlimited") |
| else a non-empty `credit_balance` (Kilo's balance, or a plan that reports one) | "Guthaben" (English: "Credit balance") with the vendor's raw string |
| else `credit_status = "none"` | the same label with the value "Keine Credits" (English: "No credits") |
| else (`has_credits`, which has nothing more to say, or unknown) | no credit row |

Display details of the spend row: the used amount is reformatted (at most one
decimal, the portal locale's decimal separator, no digit grouping) when it is a plain
decimal, and shown exactly as the vendor sent it otherwise; the limit is always
shown as the vendor sent it. A unit of `credit` / `credits` (any case) or none reads
"Credits", any other unit (OpenRouter's `USD`) is shown as the vendor named it. The
at-most-one-decimal rounding is made for credits: a USD amount under a dollar
loses its cents in the used figure (0.42 reads "0,4"), while the limit stays exact.
Showing currency to the cent is a deferred follow-up
([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)). The percent is rounded and
capped at 100; the bar turns amber from 75 % and red from 90 %, and is left off
(with the text kept) when the percent is unknown. A missing half degrades to
"`<used>` Credits used" or "Limit: `<limit>` Credits", and an unknown percent leaves
off the parenthesis. For 42.5 of 6000 credits used (1 %) the German row reads
"42,5 / 6000 Credits (1 %)" and the English one "42.5 / 6000 Credits (1%)".

A Business account whose snapshot carries only the spend control therefore shows just
its credit row, with no empty window placeholders. Under the rows the panel prints
"Zuletzt aktualisiert: …" ("Last updated: …") from `updated_at`, which is the time of
the last write, not a per-field freshness (§5.3).

**Refreshing it from the panel.** For an account the gateway can actively ask — a
connected **OpenAI or Anthropic subscription**, or an **OpenRouter or Kilo `api_key` account with
a key stored** — the panel's frame also carries an "Aktualisieren"
button ("Refresh") that calls the dedicated refresh with `?force=1` (§5.5), shows the
answer inline by its `status` (an answer the gateway delivered is not an error:
`ok` and `fresh` read as a success, "Nutzung aktualisiert"; `unverifiable` reads as a
neutral, informational note that the usage could not be refreshed and the existing
figures are unchanged; `unsupported` says the account's usage cannot be queried from
the provider), and re-reads the snapshot; a call that itself failed is a toast. The
same account also gets **one on-view-lazy refresh** (the plain call, no `force`) when
its detail view opens, so figures that went stale while nobody looked are renewed
without a click; it is best effort, its failure is silent and it never loops or
polls. Every other account (an x.ai, Google, Google (native), Custom or native `api_key`) gets
neither the button nor the call in the portal: it learns its usage from the requests it serves.
The frontend names the accounts with a pull itself (`hasActiveUsagePull`: the two subscription
vendors, mirroring the backend's `hasActiveVendorUsagePull`, and the two api-key vendors,
mirroring the registry's `UsageVia`); the backend is the authority, so a drift between the two
only shows or hides a button, and the backend still answers `unsupported` for an account it
cannot ask.

**On the dashboard.** The portal dashboard has a flag-gated section "Anbieter —
Nutzung & Limits" (English "Providers — usage & limits") that shows the user's own
vendor accounts and their limits side by side, one compact card per account (name,
vendor, a status chip when the account is not active, and the same rows in a tighter
layout). It reads the **stored snapshots through the list endpoint**
(`GET /api/portal/vendor-accounts`) and **never calls the vendor**: it makes no
refresh request, so it is safe to poll, which it does about once a minute so the
figures and the countdowns do not go stale on a dashboard left open. A card appears
only for an account that can report usage (an `api_key` account or a connected
subscription) **and** has at least one visible row; an account with no snapshot yet
is left out rather than drawn empty. When no account qualifies, before the first read,
and when the read fails, the section renders nothing, and the dashboard keeps its
tiles and routes. It is mounted only while the `vendor_accounts_enabled` master flag
is on, so a deployment that leaves the flag off never makes the request. Because it
shows only what the gateway has already learned, its figures move with the served
requests and the active pulls (§5.5), not with the vendor's own changes.

**Deferred.** API-key accounts carry no subscription window. A request's cost on a
vendor account is priced at read time from the price table and shown beside the
energy cost (§5.6); the account's own spend counter is not tracked, and neither are
OpenRouter's period and free-tier figures or a Kilo organization's balance.

**No timer.** There is no periodic refresher that would keep every account's snapshot
current on an idle clock. The usage endpoint is reverse-engineered and ToS-restricted
like the rest of the subscription path (§10), so the gateway asks it only when the
account is in use or a person looks: when somebody opens or refreshes the usage
(§5.5: human-correlated and capped by the TTL), when the account is refreshed or
connected, and, for an account whose owner switched it on, after a request the
account served (the **traffic-coupled pull**, §5.5). An idle account is never asked.

### 5.5 The dedicated usage refresh and its lazy TTL

`POST /api/portal/vendor-accounts/{id}/usage/refresh` (no body;
[API Surface](../reference/api-surface.md#vendor-accounts-anbieter)) pulls an OpenAI or Anthropic
subscription's or an OpenRouter or Kilo api key's usage **without re-listing the
models**, so the usage panel can keep
its figures current on its own (`RefreshVendorAccountUsage`,
`internal/portal/service_vendor_usage_refresh.go`). It is an **operate** call (§8): the
owner, or a CM of a `shared` or `full` account, never system scope alone (it opens the
owner's sealed credential and sends it to the vendor, so it is authorized like a
write), and **owner-only even at `shared` for a subscription account**, because the
pull renews an expired token first, the lazy on-view pull included (a CM gets
`403 vendor_account.forbidden` and nothing is renewed or written). It is gated by the
master flag.

| Call | `maxAge` | Behavior |
|---|---|---|
| plain `POST .../usage/refresh` — the **on-view-lazy** call | the lazy TTL, **5 minutes** (`portal.VendorUsageLazyTTL`) | When the account's last active pull is strictly younger than the TTL the vendor is **not asked**: the stored snapshot is answered with `refresh.status: fresh`. Otherwise it pulls. |
| `POST .../usage/refresh?force=1` — the **manual** button | `0` | Always asks the vendor. |

**The TTL is enforced on the server**, so a client that opens the view in a loop
cannot hammer the vendor. It is keyed off an **in-memory, per-account** "last active
pull" time held by the portal service (a mutex-guarded map, no column and no
migration); a restart forgets it, which costs at most one extra pull per account,
and deleting the account drops its entry. The time is **recorded only when the
vendor was actually reached**: a vendor that answered with an error, or an unusable
body, counts (a failing vendor is not asked again on every view), but a refresh that
never got that far does not. That covers an account with no usable token (not
connected, or an expired token that could not be renewed) and a context that had
already ended when the fetch returned (the connect flows' shared 5 second budget
spent on a slow model list, a cancelled request). Without that rule a pull that
never happened would make the next lazy call answer `fresh` with no snapshot for the
whole TTL. A clock stepped backward never keeps an entry fresh (a negative age is
not "fresh"), and two concurrent calls for one account may both ask the vendor (the
merged write is idempotent).

**The answer** is `200 {"usage": <the stored snapshot, as GET .usage, or null>,
"refresh": {"status", "detail"}}`, the snapshot read **after** the pull:

| `refresh.status` | Meaning |
|---|---|
| `ok` | The vendor was asked, answered usably and the snapshot was stored (merged, §5.3, for an OpenAI subscription; as fetched for an api-key account, §5.2). |
| `fresh` | The lazy TTL skipped the pull; the vendor was **not** called. It says the pull was skipped, not that the data is current: the last attempt may have failed, so the stored snapshot can be older than the TTL, or `usage` can be `null`. |
| `unverifiable` | Nothing usable could be had: no usable token, or no API key set, the vendor unreachable or answering with an error or an unusable body (Kilo's undocumented balance endpoint is expected to do so while the stored key type is unconfirmed), or a snapshot that could not be stored. The stored snapshot is kept. It says nothing about the credential (only the dispatch moves an account to `needs_reconnect`, §3.4). |
| `unsupported` | Neither an OpenAI or Anthropic subscription nor an OpenRouter or Kilo api key: a native OpenAI or Anthropic `api_key` account and an x.ai, Google, Google (native) or Custom account have no active pull; their snapshot, when they have one, only comes from the scrape (§5.1). No credential is opened. |

`refresh.detail` is a short English phrase for diagnostics; the portal keys off
`status` only. The endpoint is **fail-soft** like the models refresh: an
unreachable vendor is a `200` with `unverifiable`, never an error. The only errors
are a stranger's or unknown id (`404`, no existence leak), the master flag off
(`409`), a stored credential that cannot be opened (`409
vendor_account.credential_unreadable`: a subscription's token set or an api-key
account's key; an api-key account with **no** key set is `unverifiable`, not this)
and a store failure (`500
vendor_account.usage_refresh_failed`).

**What the portal does with it.** The usage panel (§5.4) calls the plain form once
when the detail view of an account it can ask (an OpenAI subscription, an OpenRouter
or Kilo api key) opens — a cheap stored read while the TTL holds — and the `?force=1`
form from its refresh button. Nothing polls it.

#### The traffic-coupled usage pull

A subscription's cost share is learned from the vendor's window readings (§5.6), and
a credit plan's from the usage pull's spend readings, so the figures must follow the
account's own traffic rather than wait for someone to open its view. The per-account
switch `auto_usage_refresh` (`vendor_accounts`, migration 122, **off by default**) makes
a **served vendor request** start one background pull of that account's usage
(`AutoRefreshVendorAccountUsage`, `internal/portal/vendor_usage_autopull.go`). It is
set through `PUT .../price` (the first price stored turns it on unless the request
says otherwise; a body with only `auto_usage_refresh` sets it with no price), by the
owner or a co-manager who may operate the account.

- **Trigger.** `recordUsage` calls it after a request whose recorded status is
  `success` and whose target is a vendor account, right after the passive header
  scrape. An error row is no sign the account is in use, so it never fires.
- **Caller side, in memory only, never blocking.** The call books a per-account
  **attempt slot of 10 minutes** (`vendorUsageAutoPullInterval`; an attempt counts
  whatever its outcome, an ineligible account included) with single-flight per
  account, and returns. A pull that someone else started within the interval (the
  manual refresh, a models refresh, §5.5's TTL clock) also suppresses it. A restart
  forgets the slots, costing at most one extra pull per account.
- **The checks run in the background goroutine** under its own **15 s** context
  (`vendorAutoPullTimeout`): the vendor-accounts master flag is on, the account exists,
  its switch is on and it has an active pull. An account with the switch off therefore
  costs one goroutine and two reads per interval and no vendor call. Then it runs
  exactly the manual refresh's pull body (`pullVendorAccountUsage`), including the token
  renewal through the gateway's locked refresher; there is no new auth logic. A failing
  vendor or token refresh is retried at most once per interval. Store writes of the
  pull are **detached** on their own **5 s** context (`vendorUsageStoreTimeout`), so a
  vendor that answers just before the fetch deadline does not lose its snapshot.
- **Changing the switch clears the slot**, so the next served request pulls at once.
  Deleting the account drops it too.

The reasoning for coupling to traffic rather than a timer: the pull is human- or
traffic-correlated, so the gateway's request pattern towards the vendor's undocumented
endpoint stays a function of real use, and an unused account is never polled. The cost
is that a quiet account's snapshot is as old as its last use; the share is learned from
readings taken around requests, so nothing needs the idle gap filled.

### 5.6 Cost: price table and API-equivalent

A vendor row has no energy, so its `cost_eur` stays `0` and nothing about it changes
(`cost_eur` and `CostBudget` are energy-only, [Telemetry §8.4.5](telemetry-usage-observability.md#845-cost-and-currency);
vendor cost has limits of its own, §5.7).
What a vendor request costs in vendor terms is a **separate, read-time** figure, computed in
`portal/service_vendor_cost.go` and never stored (no column on `usage_events`).

**The price table (`internal/pricing`).** An immutable `Table` is a base list plus the
admin's overrides. The base is the **admin price list** (below) when one is stored, else the
**embedded snapshot** `litellm_snapshot.json`: a filtered copy of LiteLLM's
`model_prices_and_context_window.json` at a pinned source commit (`_meta.source_commit`,
`fetched_at`), reduced to the text models (LiteLLM `mode` `chat` or `responses`, the latter
being the Responses-only Codex and `-pro` families) of the providers `openai`, `anthropic`,
`gemini`, `xai` and `openrouter` and to the six numeric price fields (input, output,
cache read, cache write, and the input/output price above 200k tokens). Prices are USD
per token. `make update-model-prices` (`scripts/update-model-prices.sh`) regenerates the
snapshot; the MIT license of the data is in `THIRD-PARTY-NOTICES.md`.

- **`Lookup(vendor, model, accountPrefix)`** walks one candidate chain, in this order: the
  exact name, `<provider>/<name>` (`google` and `google_native` map to LiteLLM's `gemini`), the
  same two after stripping the account's `model_prefix` plus `-`, then each of those with a
  trailing `-YYYY-MM-DD` or `-YYYYMMDD` removed. At **each candidate** it checks the admin
  override first and the snapshot entry second, and the first hit wins. An override therefore
  applies wherever the entry of the same name would: an override on a listed id such as
  `gemini/<name>` is hit by a request that reaches that candidate; an exact-name override
  still wins over everything, even at 0; a dated list entry still beats an override on the
  undated name (the dated candidate comes first, the undated one only after the date is
  stripped); and a 0/0 override now also catches a request that would otherwise fall back to
  an undated entry. A snapshot entry with **zero input and zero output price counts as
  unpriced** and is skipped; an override is never skipped, whatever its price. An override has
  no long-context tier: it replaces the whole price, including the list's above-200k prices.
  `Entries` returns the active table's models for the browser below
  ([ADR-130](../09-architecture-decisions.md#adr-130--price-overrides-match-along-the-lookup-chain-and-are-edited-in-the-price-browser)).
- **`CostUSD(tokens)`**: input, output, cache read and cache write tokens at their prices; a
  zero cache price falls back to the input price. A request whose prompt side (input + cache
  read + cache write) exceeds **200,000** tokens uses the above-200k input/output price where
  the entry has one. An aggregate is priced per request's tier (`CostUSDTier`), not by its
  summed tokens.
- **Overrides** are the system setting `vendor_model_price_overrides`: a JSON object
  `{"<model>": {"input": …, "output": …, "cache_read"?: …, "cache_write"?: …}}` in **USD per
  1M tokens** (`ParseOverrides`/`FormatOverrides`); an unknown field, a missing input or
  output, or a negative or non-finite value is `400 system.price_overrides_invalid`.

**The price browser** is the only override editor. In System settings the price list section
has a **Models & prices** button that opens a modal fed by `GET /api/system/price-list/models`
(admin only): every model of the active list with its list prices (the above-200k prices
included), the admin's override beside it, and the overrides whose id is not in the list.
The list is returned sorted by id and includes the entries priced 0/0, shown as "no price".
The modal searches, filters to the overrides, and edits a row's four base prices; **Apply**
keeps an edit, **Add model** adds an id that is not listed, and **Save** writes through the
unchanged `PUT /api/system/settings` with `vendor_model_price_overrides`. The saved object
holds the existing overrides plus the rows the admin applied or added, and nothing else:
opening a row does not create an override. Because the modal writes back the whole set, the
read is strict: if the settings read or the read or parse of the active list fails, the route
answers `500 price_list.failed` instead of an empty override list or the built-in list, so a
save can never drop overrides that merely failed to load. Stored overrides that no longer
parse are `409 price_list.overrides_unreadable`; the modal shows a localised message with an
action to clear the stored overrides (confirmed, then an empty
`vendor_model_price_overrides`). Pricing reads stay fail-soft (below). Four Gemini models appear
twice in the list, bare and as `gemini/<name>`; for a bare request the bare entry is reached
first (when it is priced), so the modal hints on the prefixed row which row such requests use.
In the same way about forty dated ids are listed next to their undated base id; a request for
a listed dated id uses its own entry, so an override on the undated row does not reach it
(an unlisted dated id does), and the undated row carries a hint naming the listed versions.
Staged changes stay in the modal until **Save**, with a summary of them beside it; while a row
is being edited, search, the overrides filter and paging are disabled. The former "Model
prices" panel in System settings is gone.

**The admin price list** replaces the embedded snapshot without a release. It is one stored
row (`pricing_price_list`, migration 121), changed only when an admin acts, never on a timer:
`POST /api/system/price-list/load` fetches the URL in the setting `pricing_source_url` (default:
LiteLLM's raw `main` file; http or https only, redirects to other schemes refused,
link-local, unspecified and multicast addresses refused at dial time),
`POST /api/system/price-list/upload` takes a multipart file (field `file`), and `DELETE
/api/system/price-list` returns to the built-in snapshot. All four routes (with `GET`, the
status) are admin-only. **Load now fetches whatever host the URL names, private and
loopback hosts included** (an internal mirror is a legitimate source): only link-local
targets (among them the cloud metadata address `169.254.169.254`), unspecified and multicast
ones are refused, checked on the resolved address of every connection so neither a DNS name
nor a redirect gets around it. Only a system admin can set `pricing_source_url` or trigger
the load, and the answer echoes only the HTTP status of a non-2xx response or the transport
error, never the fetched body (a 2xx body that is no price list yields `400
price_list.invalid` with the JSON parse error, which names at most the offending character).
Either input passes through `pricing.FilterLiteLLM`, so the stored
body has the snapshot's shape; the limits are 20 MB and a 30 s fetch. The filter keeps a
price only when it is finite, not negative and at most 0.01 USD per token (10,000 USD per
1M tokens), and a model only when its id has at most 256 bytes: the list's prices drive the
enforced cost limits, so a negative price would turn spend negative (no limit ever trips),
an overflowing one would be dropped as non-finite and a huge one would block every limited
user. Building a table from a stored list applies the same checks again (an implausible
price counts as missing), so a list stored before them cannot keep its bad values. The table is memoised
on the overrides and the list's identity, and a read or parse failure falls back to the
embedded table or to no overrides (one warning), so pricing never blocks a read. Only the
price browser's route (`GET /api/system/price-list/models`) is strict about that failure.

**What a row, a total and a group carry.** Only token-metered vendor rows (`account_id` set,
empty `billing_unit`) are priced, at the effective provider model.

- `api_equiv_usd`: the row's tokens at the list price, the same figure for every account type.
- `vendor_cost` with `vendor_cost_unit` (`EUR` or `USD`) and `vendor_cost_method`: for an
  **api-key** account the cost is the API-equivalent (method `api_price`), converted to EUR
  when the system setting `currency_usd_per_eur` is positive and left in USD otherwise. A
  **subscription** account whose owner entered a price gets its **share of the plan fee**
  (methods `learned`, `fallback_learned` or `manual`, see "The subscription share"
  below), converted the same way. A subscription account with no price, or a deleted
  account, gets the API-equivalent only, method `none`.
- A subscription row also carries `vendor_cost_factor` (the factor it was priced with) and,
  for a learned factor, `vendor_cost_evidence_usd` (the API-equivalent spend that factor
  was learned from), for the tooltip. That spend is the whole account's, so it is set only
  when the viewer may operate the account (the owner, or a co-manager at `shared` or `full`)
  or is an admin (admin or system admin, who may see every user's costs); a user who only
  uses a shared account keeps the method and the
  factor without it (`vendorEvidenceVisible`).
- A model without a price carries no figure and counts toward `vendor_unpriced_requests`.
- `GET /api/portal/usage/stats` totals `total_api_equiv_usd`, `total_vendor_cost_eur`,
  `total_vendor_cost_usd` and `vendor_unpriced_requests`; `usage/groups` buckets carry
  `api_equiv_usd`, `vendor_cost_eur`, `vendor_cost_usd` and `vendor_unpriced_requests`. Both
  come from `usage.Store.VendorTokenSums` (token sums per group value, account, effective
  model and long-context flag) priced by `priceVendorBuckets`, so a total does not depend on
  a page of rows. EUR and USD totals stay apart when no factor is set. Each also carries an
  estimate flag (`total_vendor_cost_estimated`, `vendor_cost_estimated`), set when the sum
  holds a subscription share; the cost report's `estimated` is the same flag.

**Display.** The portal shows one cost column: the energy cost plus the vendor cost, a `≈`
before an estimated vendor figure (`learned`, `fallback_learned` or `manual`) and `+ $ x` for a
USD amount that could not be converted to EUR. A subscription row's tooltip names the
API-equivalent, the method and the factor ("learned from $12.50 of use"); a subscription
row without a price shows the API-equivalent as a hint instead.

#### The subscription share

A subscription's plan fee is flat, so what one request "cost" is an estimate: the request's
API-equivalent, turned into its share of the plan fee through a factor learned from the
vendor's own usage readings. It is computed at read time (`portal/vendor_cost_resolver.go`,
`vendor_cost_calibration.go`), never stored, and never enters `cost_eur` or the energy
budget; the vendor cost limits of §5.7 count it
([ADR-126](../09-architecture-decisions.md#adr-126--the-subscription-share-is-a-read-time-estimate-from-a-learned-per-window-factor)).
An account is priced by one of two plans, both carried as one rule, a request costs
`api_equiv * factor / 100 * window_price`:

- **Window plan** (the default). The vendor's long usage window, keyed by its reset time.
  The factor `k` is **window percentage points per USD** of API-equivalent; the window
  price is `monthly_price * window_minutes / (30.4375 * 1440)`.
- **Credit plan**, below.

**What is stored per request.** Migration 122 adds four columns to `usage_events`: the long
window's used percent, its reset time, its length in minutes and a marker that the response
also carried another model family's reading. They come from the upstream response headers of
a vendor-account request (`parseVendorWindowReading`): for Anthropic the
`anthropic-ratelimit-unified-7d-utilization` fraction (scaled to a percent) and
`anthropic-ratelimit-unified-7d-reset`, with the fixed length of seven days; for OpenAI (Codex) the
`x-codex-secondary-used-percent`, `x-codex-secondary-reset-at` and `x-codex-secondary-window-minutes`. The reset is normalised to
whole seconds UTC so one window is one key. A row without a reading stores percent `-1`, no
reset and length `0`, as does every row from before the migration, so the upgrade changes no
figure. **VERIFY-LIVE:** the header reading is assumed to reflect the request **start**
(response headers precede a stream's output); the constant `windowReadingAtStart` orders rows
by their start time and flipping it orders them by their end and changes segment membership.
It is unverified against a live vendor (§10).

**Which readings count.** A row's reading counts for a window only when the row has an
account, its percent is `>= 0`, its reset is set **and equals that window's end**; a row that
carries another window's reset is not evidence for this one. A row marked as another model
family's reading is left out of the readings, but its spend still counts.

**Learning the factor.** Per window, the readings are put in time order; two consecutive
readings no further apart than **10 minutes** form a segment, and the rows that started in
`[reading a, reading b)` are that segment's spend, priced at the **current** price table (a
corrected price list reprices the history, and so the factors). A segment is dropped when:

- one of its rows is unpriced (an unpriced row breaks the segment);
- the rise is `0` and so is the spend;
- the rise is above `max(1 point, 3 * kPrev * spend)`, i.e. use outside the gateway, where
  `kPrev` is the factor of the most recent **established** window among the 8 before this
  one; with no earlier established factor (`kPrev == 0`) this outlier rule is off, and only
  the next rule drops segments;
- there is a rise but no gateway spend.

The window's factor is `sum(rise) / sum(spend)` of the kept segments, and it is
**established** once those segments hold at least **5 USD** of spend and **3 points** of
rise. The previous-window chain is computed back to the account's first window, so a window's
`kPrev` does not depend on how far a request looks back.

**Which factor prices a row.**

| Situation | Method | Factor |
|---|---|---|
| the row's own window is established | `learned` | that window's factor |
| the window is not, an earlier established window exists among the 8 before it | `fallback_learned` | the most recent of them |
| a row **without a usable window** (no reset, an unknown length, a window the index does not know): an established window ends at or before the row's time | `fallback_learned` | the most recent established window at or before the row |
| nothing established | `manual` | the owner's manual factor, over an assumed window of **10 080 minutes** for a row without a window |
| no manual factor either | `none` | the API-equivalent only |

The price in force is the one valid at the window's start (at the row's time for a row
without a window); **before the first price entry the earliest price applies**, since the
subscription existed before its price was entered. A later change applies from its
`valid_from` on, but a window (or credit period) is priced with the price in force at its
**start**, so a change in the middle of a window or credit period takes effect with the next
one (a v1 approximation; the row path and the aggregate path agree on it). The window index (each distinct reset with its length, read from the
account's rows) is cached for 60 s. A calibration is cached on the Service keyed by the
plan kind, the account, the window's reset and length, the account's vendor and model
prefix and the **price-table version**: a **closed** window (its reset has passed) is kept
for 24 h, the open one for 60 s. The account's prices are read fresh on every call, so a
new price needs no cache expiry.

#### Credit plans

A Business-style account whose usage snapshot carries a spend control counted in credits
is a **credit plan**: it is detected only when the snapshot's `spend_unit` starts with
`credit` (any case) and `spend_limit` parses as a number above zero (a capped USD spend,
OpenRouter's or Kilo's, is not one). Its "window" is the **credit period**, keyed by
`spend_reset_at`:

- The factor is **credits per USD** of API-equivalent, so a request costs
  `api_equiv * k * monthly_price / spend_limit`, and the **manual factor means credits per
  $1** for such an account.
- The readings are the pulls' own. Every usage pull records the spend used and limit of the
  snapshot **as fetched, before the merge** into the stored row, in
  `vendor_account_credit_readings` (migration 122; one row per pull whose spend amounts
  parse), kept **90 days** and pruned at most once an hour. Segments use a **20 minute**
  gap, and rows are placed by their end time. The same established thresholds apply (5 USD,
  3 credits) and the same outlier rule, window chain and fallbacks.
- A period spans from the previous period's end (the first one from 31 days before its
  reset, or an earlier first reading) to its own reset, so a row belongs to the period by
  its creation time alone.

#### Price entry and the usage pull

The owner (or a co-manager at `shared`) enters the monthly price in the account's detail
view ("Subscription price" panel, subscription accounts only; operate rights, since a
member never sees it): `PUT .../price` appends an entry with a currency (`EUR` or `USD`), an
optional manual factor and an optional `valid_from`, and the history is append-only
([API Surface](../reference/api-surface.md#vendor-accounts-anbieter)). A `EUR` price is
shown in EUR; a `USD` price converts to EUR when `currency_usd_per_eur` is set and stays
USD otherwise. The same panel carries the switch for the traffic-coupled pull (§5.5); the
switch works before any price exists, since a price is only worth something once readings
accumulate.

#### The cost report

`GET .../costs` is the account-wide report behind the account's "Costs" panel
(`VendorAccountCosts`, `service_vendor_cost_report.go`): every request the account served,
**whoever sent it**, as **totals only** (no request, prompt or time). It is a new, narrow
read, an aggregate over `usage_events` filtered by `account_id` behind the vendor **operate**
gate (the owner, or a co-manager at `shared` or `full`; a member who can only use the account
gets `403`, a stranger `404`): it does not widen the Activity scope, and every figure is
priced through the same `priceVendorBuckets` path Activity's stats and groups use, so the
numbers agree.

- **Range.** `from` and `to` are snapped to whole **local days** at `tz_offset` (the client's
  offset at `to`, one fixed offset for the whole range, so a DST change inside it shifts the
  days beyond it by the difference): `from` to the start of its day, `to` to the end of its.
  The default range is the 31 days before `to`; the longest is **400 days**. The report
  never resolves finer than a day, so an operator cannot narrow it to time another user's
  requests.
- **Rows** are per local day, ISO week (Monday) or month; the optional **breakdown** is per
  model or per user. A user is labelled by display name, otherwise by the **first 8
  characters of the id, never the e-mail address** (the viewer is the owner or a
  co-manager, not necessarily an admin); a service token's requests count under the
  **service**, not the user, so nothing counts twice. A user or service that no longer exists
  is flagged `deleted` (the portal names it from the key). The largest API-equivalent comes
  first.
- **Cost.** Each figure block carries the cost in its own unit (`EUR`, `USD` or empty when
  nothing in it has a cost), with `cost_usd_extra` for a USD part that cannot be converted
  next to a EUR cost (never summed into it) and `estimated` for a subscription share.
  Unpriced requests count in requests and tokens only.
- **Subscription extras** (priced subscription accounts only): the **value line** of the
  month the report ends in (the month's API-equivalent against the monthly price in force,
  as a ratio, `0` when a EUR price cannot be converted); for a window plan one **window
  control figure** per window that overlaps the range, and for a credit plan the **credit
  period total** (`spend_used / spend_limit` times the monthly price in force now).
- **The window control figure** compares the window's observed rise (last minus first
  reading, never negative) valued at the window price with the gateway's own summed
  per-request cost in that window, which includes the requests carrying the window's reset
  **and the window-less requests** created in its span (from its start, or the previous
  window's reset if later, to its reset), whatever factor priced them; the difference (never
  negative) is the part the gateway's requests do not explain, i.e. use outside the gateway
  or estimation error. Each window figure covers the **whole window**, whatever the range.

The portal's Costs panel shows the report with a day/week/month and a by-model/by-user
toggle and these control lines; the dashboard's vendor card carries a one-line
current-month cost for an account the viewer may operate, read through the same endpoint
and polled with the card.

### 5.7 Limits

Vendor cost can be capped per period, with a **tolerance band** above each cap: past the cap
requests still pass with a warning, and only past cap plus tolerance are they refused
([ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback)).
The band exists because a subscription share is an estimate (§5.6). The limits are separate
from the principal limiter's energy `CostBudget`, which is unchanged.

**Three kinds.**

| Kind | Set by | Caps | Stored in |
|---|---|---|---|
| `per_user` | the account's owner or a co-manager (§8.1) | what each other user or service spends **on this account**; the owner is exempt | `vendor_account_cost_limits`, scope `per_user` |
| `budget` | an admin, on a user or a service | what the principal spends on **any** vendor account | four `principal_limits` columns (`vendor_cost_budget`, `_currency`, `_period`, `vendor_cost_tolerance_pct`) |
| `total` | the account's owner or a co-manager | the account's spend by **every** principal, the owner included | `vendor_account_cost_limits`, scope `total` |

Both tables arrive with migration 123 ([Data Model](../reference/data-model.md#4-migration-history-129-migrations));
the account rows cascade with the account. Each limit has an `amount` above 0, a `currency`
(`EUR` or `USD`, case-sensitive), a `period` (`day`, `week` or `month`, default `month`) and a
`tolerance_pct` from 0 to 100 (default 10, and 0 is a hard cut). Anything else is
`400 vendor_limit.invalid`, and nothing is written. One per-user cap applies to every other
principal; there are no per-user overrides.

**What counts as spend.** The spend of a limit is the vendor cost of its scope in its current
**UTC calendar period** (`routing.PeriodStart`, the boundaries of `CostBudgetPeriod`, so a
user's energy and vendor budgets roll over together), computed by `VendorLimitsFor`
(`portal/service_vendor_spend.go`) with no stored figure:

- It reads `usage.Store.VendorTokenSums` and prices the buckets through `priceBuckets`, the
  path of the cost column (§5.6). It counts `api_price`, `learned`, `fallback_learned`,
  `manual` and a credit plan's share; a row with method `none` counts 0, and the
  API-equivalent never counts.
- The scope is set on the query directly, not through the viewer's usage scope: `per_user`
  is the account plus the principal, `budget` the principal on any account, `total` the
  account with every principal. A user principal filters by `user_id`, a service principal
  by `service_id` (service-token rows carry no user, so the two never overlap). A service
  token without a service id counts as no principal, so only the total applies to it.
- A cost in the other currency is converted with `currency_usd_per_eur`. Without that
  factor it counts 0, and the reading carries `conversion_missing` (the portal shows
  "Umrechnungsfaktor fehlt" / "Conversion rate missing").
- **Status:** with `ratio = spend / amount` the limit is `ok` below 1, `warning` from 1 up to
  `1 + tolerance/100`, and `blocked` from there on. The gateway's client display uses the
  same comparison, so both agree at the edge.
- **Cache:** a spend reading is cached for 30 s per (kind, account, principal, period start,
  currency); concurrent misses share one load, which runs detached from the caller with a
  10 s cap. The limit configuration (principal limits, account limits, the owner lookup) is
  cached for 30 s as well. Every limit write invalidates it in the process that served the
  write; other gateway instances see the change within the 30 s TTL. A failed read is cached
  for 3 s.
- **Fail-open:** a spend read that fails gives a `Failed` reading and the request is allowed;
  a configuration read that fails allows the request with no readings, and the gateway logs
  that failure at most once a minute per account.

**Enforcement.** `resolveTarget` (`internal/gateway/inference_resolve.go`) runs the check
(`vendorCostGate`, `vendor_cost_gate.go`) right after `Resolve` returns a target with a
`VendorAccountID`, before the upstream call. Every path that can serve through a vendor
account resolves there: chat completions, Messages, Responses (native passthrough and
translate), Decisions and System One, the voice-chat legs and the vendor group failover's
re-resolve. Self-hosted targets are never checked. Realtime, images, speech, transcription and
live transcription never reach a vendor target (their required capabilities make them
ineligible for vendor routing), so the check never fires there. Admission
(`PrincipalLimiter`) is unchanged. A blocked reading moves the request as follows:

- **`budget` blocked:** one re-resolve with `inference.Request.SkipVendorAccounts` set, which
  skips both vendor branches of the resolver. A self-hosted mapping of the same model serves
  the request, with no vendor readings; otherwise it is refused. It never moves to another
  vendor account. `budget` ranks before `per_user` and `total`, so the self-hosted fallback is
  tried also when an account limit is blocked too.
- **`per_user` or `total` blocked on a group member (§12):** re-resolve with the blocked
  account in `ExcludeVendorAccountIDs`, and accept only a target of the **same group** that
  is not excluded, as the 429 failover does (§12.4). The re-resolve probes first
  (`ProbeVendorAccounts`) and resolves for real only for the member the probe found, so a
  group out of members is refused at once, without waiting in the admission queue of a
  self-hosted mapping of the same name and without an affinity pin or a demand signal. The
  new member is checked in turn. When no member is left, the request is refused, and the
  refusal names the kind that blocked the **first** resolved account. Excluded members do not
  return through the group's earliest-free fallback, which is off while exclusions are set.
- **`per_user` or `total` blocked on a single account:** refused at once, without a
  re-resolve, so a blocked account never silently lands on another account or on a
  self-hosted model.
- An admission timeout or a cancelled context during a re-resolve is passed through as that
  error, not turned into the refusal. Only the budget fallback's self-hosted resolve can wait
  in an admission queue; a group member's probe cannot, and the real resolve after it parks
  only when the routing changed in between.

**The refusal.** `429`, code `limit.vendor_cost_exceeded`, `X-Should-Retry: false`, and one
sentence per kind, which names no amount:

| Kind | Sentence |
|---|---|
| `budget` | `vendor cost budget exceeded; ask your gateway administrator to raise it` |
| `per_user` | `your share of this vendor account is used up; ask the account owner to raise it` |
| `total` | `this vendor account's cost limit is reached; ask the account owner to raise it` |
| `total`, the caller operates the account | `this vendor account's cost limit is reached; raise it in the account's limits` |

The caller operates the account when it is exactly whom the `/limits` write gate
(`authorizeVendorAccountOperate`) admits: the owner (known from the routing target), or a
co-manager while the account is `shared` or `full`. System scope alone does not count,
because it never bypasses a write and the limits page would refuse that caller; a
system-scope token whose user is a co-manager does. The co-manager arm is the portal's
`VendorAccountOperator`, built on the same helpers as the gate, cached per principal and
account with the TTLs of `rateLimitFiguresEntitled` but under its own key namespace, since
the figures question (`VendorAccountUsageManager`) does admit system scope. A failed lookup
gives the non-operator sentence.

On `/v1/messages` it is the `billing_error` body of [Compatibility & Inference
§9.4](compatibility-and-inference.md#94-claude-code-display-of-the-gateways-own-limits), and on
`/v1/responses` the `usage_limit_reached` body of
[§9.6](compatibility-and-inference.md#96-codex-display-of-the-gateways-own-limits) with the promo
`OP AI Gateway: ` plus the sentence; their usage-limit headers go out only for a token with
`send_usage_limits`. Every other path answers the `apierror` envelope, and the voice-chat
ticket refuses the same way when its LLM leg is blocked. A refused request writes no usage
row. After a vendor 429 the group failover re-resolves through the same check, and a cost
refusal there ends the failover with the vendor's own answer.

**Display.**

- **Portal.** The admin's limits editor for a user or service (`LimitsEditor`) has a
  "Vendor cost budget" group (amount, currency, period, tolerance) and shows the current
  spend, status, reset and the conversion hint. An account's management view has a
  **Limits** panel for the per-user and total caps; it shows the total's reading and, per
  user or service, the spend against the per-user cap, read once grouped by user and once by
  service over that cap's period. Every non-owner principal with vendor requests on the
  account in that period has a row, also one whose requests are all unpriced (spend 0). The
  owner is not listed, labels follow the cost report (no e-mail address), and a failed read
  leaves the list empty. When the per-user cap's currency differs from cost on the account
  and no factor is set, each affected row carries `conversion_missing` and the view
  `per_user_conversion_missing`, and the panel shows the conversion hint next to the
  per-user scope.
- **A failed spend read** reaches every portal reading as `failed: true` without a spend.
  The editor, the panel and the read-only view show its status as unavailable, never as OK,
  and the dashboard's vendor card shows an "unavailable" line when no other reading is in
  its band or blocked.
- **Self view.** `GET /api/portal/me/vendor-limits` returns the readings that apply to the
  caller: the budget, and per account it can route to its `per_user` (unless it owns the
  account) and `total`. A `total` carries `spend` and `amount` only for a caller who may
  operate the account or when the owner shares usage with members (§1.3); otherwise it
  carries only the status and the reset. The member's read-only account view shows these
  readings, and the dashboard's vendor card shows a warning line when one is in its band or
  blocked (blocked wins).
- **Claude Code and Codex.** The served account's readings join the request's standing as
  kind `vendor_cost` after the check. In the band Claude Code shows the true percentage and
  Codex a full window, and a `total` the caller may not see in figures goes out as a status
  only ([Compatibility & Inference §9.4](compatibility-and-inference.md#94-claude-code-display-of-the-gateways-own-limits),
  [§9.6](compatibility-and-inference.md#96-codex-display-of-the-gateways-own-limits)).

Every displayed figure goes through the same spend helper and cache as enforcement, never
through the cost report's local-day ranges, so the figure shown is the figure enforced, up to
the 30 s cache.

## 6. Dynamic model discovery and the model prefix

The catalog of an OpenAI or Anthropic account is seeded at creation from a small
static set, and that set is only a guess (§10): a ChatGPT subscription's Codex
backend serves newer model generations than any list kept in this repository, and
a vendor renames or retires models without notice. So the gateway asks the vendor
which models the account's **own credential** can really use and **replaces** the
guess with the answer. The static set stays as the create-time fallback and as
what an account keeps whenever discovery yields nothing. The preset vendors, the
OpenAI-compatible ones (§4.4) and native Gemini (§4.5), seed **nothing**: their
catalog starts empty and is filled by a best-effort discovery at create (when the
account is created with its key, §6.2) and by the refresh.

Discovery is split like the validation probes (§3.5). One fetcher per credential kind lives
in `internal/vendorauth` (`discover.go`, `openai_compatible.go` for the
OpenAI-compatible vendors and `gemini.go` for native Gemini) and never returns an error — only a list
and a status, `ok` or `unverifiable`. The service around it
(`portal.Service.RefreshVendorAccountModels`, `service_vendor_discovery.go`)
opens the sealed credential, picks the fetcher, validates and caps what the
vendor sent, applies the account's prefix and replaces the rows in one
transaction.

### 6.1 Where the list comes from

| Credential | Request | Kept | Provenance |
|---|---|---|---|
| OpenAI **subscription** | `GET https://chatgpt.com/backend-api/codex/models?client_version=<V>` with `Authorization: Bearer`, `ChatGPT-Account-Id` (left out when the account id is unknown) and `originator: codex_cli_rs` | entries whose `visibility` is `list` **and** whose `supported_in_api` is `true`; slug and display name | reverse-engineered, **live-confirmed** |
| OpenAI **`api_key`** | `GET https://api.openai.com/v1/models` | ids that look chat-capable (below), plus the OpenAI Decisions models by name (`gpt-6-luna`); the listing has no display name, so the id doubles as one | documented public API |
| Anthropic **`api_key`** | `GET https://api.anthropic.com/v1/models?limit=1000` with `x-api-key`, `anthropic-version` | every `data[].id` with its `display_name` | documented public API |
| Anthropic **subscription** | the same URL with `Authorization: Bearer`, `anthropic-beta: oauth-2025-04-20`, `anthropic-version` | as above | reverse-engineered, **VERIFY-LIVE** |
| **OpenAI-compatible `api_key`** (x.ai, OpenRouter, Kilo, Google, Custom) | `GET {base}{prefix}/models` with `Authorization: Bearer`, the URL composed by the portal from the account's `base_url` and its preset (§4.4) and fetched by `vendorauth.DiscoverOpenAICompatibleModels(modelsURL, key)`, **not** through the provider client | every `data[].id`; display name from `display_name`, else `name` (OpenRouter sends `name`), else the id. For Google a leading `models/` is stripped from the id (and from a display name that was only the id standing in) | the providers' own endpoints, confirmed live 2026-10-10, **VERIFY-LIVE** |
| **Google (native) `api_key`** (`google_native`) | `GET {base}/v1beta/models?pageSize=1000` with `x-goog-api-key`, the URL composed by the portal from the account's `base_url` and its preset (§4.5), following `nextPageToken` for at most 20 pages, fetched by `vendorauth.DiscoverGeminiModels(modelsURL, key)`, **not** through the provider client | only entries whose `supportedGenerationMethods` contain `generateContent` (the listing also carries embedding and other models); the `models/` resource prefix is stripped from the id (and from a display name that was only the id standing in). A listing still paging after the cap is `unverifiable`, never a truncated catalog | Google's documented endpoint, shape and method vocabulary **VERIFY-LIVE** (§10) |

An OpenAI api-key listing names every model the key reaches, with no capability
data, so it is narrowed by a small heuristic: the `gpt-*`, `chatgpt-*` and
o-series families (and fine-tunes of them), minus ids that mark an embedding,
speech, image, moderation, realtime or completion-only model. **The OpenAI Decisions
models are kept by name on top of the heuristic** (`isServedOpenAIAPIKeyModel`:
`routing.IsOpenAIDecisionModel` or chat-capable). `gpt-6-luna` already passes the `gpt-*` chat heuristic today, so the name match only guards against a future marker that would drop it (§4.2, *Api-key Decisions*, [ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)). A model the rule
does not recognize is left out — a missing model is added by a newer rule, while
a non-chat model offered wrongly fails every request routed to it. **That heuristic
stays OpenAI-only**: the OpenAI-compatible vendors keep every listed id exactly as
the provider sends it (an aggregator's catalog is the point), and the per-token
vendor access and the prefix (§11, §6.5) are what scope which of them a token sees.

**What "live-confirmed" covers, and what it does not.** The operator ran the
Codex catalog request against a real subscription and got the real catalog: the
endpoint, the three headers and the response shape are known to work, and the
answer listed model ids no static list here held (for example `gpt-5.6-luna`,
`gpt-6-luna`, `gpt-6.1-sol`). That settles the request, not the backend: it is
still undocumented, reached under the subscription path's Terms caveats (§10),
and free to change without notice. The two api-key rows are the vendors'
documented public listings. Whether Anthropic serves a consumer OAuth bearer a
model list at all is **unconfirmed** (VERIFY-LIVE): whenever that endpoint
answers with anything but a usable list the result is `unverifiable` and the
account keeps its static seed.

### 6.2 When it runs

- **At connect.** After a subscription's tokens are stored — by token import,
  code paste or device code alike — a discovery runs best-effort under a bound
  of 5 seconds for the whole of it (token refresh, fetch and write, and for an
  OpenAI subscription the usage pull that follows, §5.2). A vendor
  that hangs adds at most that to the connect; whatever goes wrong is logged
  without a credential and the connect still succeeds with the models it had.
  The import and complete responses carry the account as it then serves; the
  device poll only reports `connected`, and the portal re-reads the account.
- **At create (preset accounts).** Creating an OpenAI-compatible or native Gemini
  account **with its key** runs the same discovery once, best-effort and under the same 5-second
  bound, because these accounts have no static seed and would otherwise serve
  nothing until the first refresh. For OpenRouter and Kilo the trailing usage pull
  of §5.2 rides along inside the same bound, so a new account can show its limit or
  balance at once. It never fails the create: whatever goes wrong
  is logged without the key and the account keeps its empty catalog. An account
  created without a key, or whose key is set or replaced later through the update
  request, does not discover by itself; the refresh below is how it fills.
- **On demand.** `POST /api/portal/vendor-accounts/{id}/models/refresh` — the
  "Modelle aktualisieren" button of the account's Models panel in the detail view
  — runs the same discovery and may wait for the vendor client's own 10 second
  timeout, twice for an OpenAI subscription or an OpenRouter or Kilo api key (the
  model list, then the usage pull of §5.2; [API Surface](../reference/api-surface.md#vendor-accounts-anbieter)).
  An `api_key` account has no connect step, so this is how it leaves the static
  seed.
- **Never otherwise.** No request path, background job or startup step runs a
  discovery, and migration 83 rewrites no catalog: an account that predates it
  keeps its rows until its owner refreshes or reconnects.

### 6.3 Fail-soft

Discovery never reduces what an account already serves and never blocks a
connect. When the vendor cannot be asked, answers with any non-2xx status (a 401
included — that is not a verdict on the credential; the test-connection action
is, §3.5), redirects, sends a body that is not a catalog, or lists nothing
usable, the existing rows stay exactly as they were and the answer is
`status: unverifiable` with a one-line `detail`. An **empty** list is
deliberately `unverifiable` and not "OK, no models": a changed vendor schema or
a filtered-out catalog is far likelier than a credential with no models, and an
empty OK would let a schema change wipe a working set. A missing credential (no
key set, subscription not connected) reads `unverifiable` too.

**The decision models are kept across a refresh.** The seed catalog of an OpenAI api-key account
carries `gpt-6-luna` (the OpenAI Decisions model, §4.2), and whether `api.openai.com/v1/models` lists it is
**not known** (§10). So after a successful discovery, `withOpenAIDecisionModelRows` adds back a row for every
decision model the vendor's listing lacks, for an OpenAI api-key account only (never a subscription or another
vendor's account), with the account's current prefix like any discovered row. Those re-added rows are **not
counted as discovered** (`refresh.discovered` and the `detail` text count what the vendor listed) and **do not
satisfy** the "lists nothing usable" test above: a listing whose only usable model is the kept one is still
`unverifiable`, and the existing rows stay. Only a stored
credential that cannot be opened (lost key, corrupt blob) is an error,
`409 vendor_account.credential_unreadable`; after a connect it is logged and
ignored.

**An expired token is renewed first.** The vendor answers an expired access token
with a 401, so a subscription access token that is past its expiry and has a
refresh token is renewed through the gateway's own locked refresher before the
vendor is asked: `Server.RefreshVendorSubscriptionTokens`, the refresh the
dispatch itself runs under its per-account lock (§3.4), handed to the portal at
start-up so the two cannot race for the single-use refresh token. The portal never refreshes by
itself. The renewed set is read back from the store, so the fresh token is the
one sent. If the refresh fails the result is `unverifiable` with a retry-or-
reconnect note. If the vendor **rejected the refresh token**, the refresher has
already moved the account to `needs_reconnect`; the response says to reconnect
and its `account` reports the new status, not the one loaded before. A token with
no refresh token can never heal and is simply tried. Because a rotated refresh
token is single-use, the renewal is not cancelled when the request ends — a
client that disconnects, or the 5 second connect bound, only stops the wait (the
discovery reports `unverifiable` on time) while the refresh runs to completion
under a bound of its own and persists its result.

### 6.4 What is stored, and how it is bounded

What the vendor sends becomes model ids, header values and rendered text, so it
is untrusted and capped before it is stored:

- **At most 1000 models** per discovery (raised from 500 for the aggregators:
  OpenRouter lists about 460 models and Kilo about 390 at the time of writing, and
  both are growing). Entries beyond the cap are counted as dropped in
  `refresh.detail`.
- **Slug:** 1 to 128 bytes, from `A-Z a-z 0-9 . _ ~ : / @ + -`, starting with a
  letter or digit and containing no `..` — the URL-path-safe subset a model id
  needs to travel in `/v1/models/{id}`, JSON and logs. It is used exactly as
  sent (no trimming, no case change), since it is the id the vendor expects back.
  An entry whose slug fails the rule is dropped, and a repeated slug is stored once.
- **Display name:** trimmed, printable ASCII only (`0x20`–`0x7E`) and at most 128
  bytes, cut if longer. A name with anything else is stored as `''` and the UI
  falls back to the model id, because a hostile one would be rendered.
- **Response body:** the discovery fetch has its own **8 MiB** limit, separate
  from the 1 MiB the credential probes and token endpoints share, because the
  live Codex catalog already weighs about 0.6 MiB (every entry carries its base
  instructions) and grows with each model; the shared cap would soon cut it into
  an unparseable body, a silent `unverifiable` for a working credential.

`refresh.detail` says how many models were stored and, when entries were
dropped, how many. It carries no credential and no vendor text. The write is a
whole-set replace under a per-account lock (`accountLocks`), the same lock the
prefix re-label (§6.5) takes, so a discovery and a prefix change that overlap
cannot undo each other; the account is re-read inside the lock, so a prefix
changed while the vendor was being asked is the one applied.

### 6.5 The model prefix

An account's optional `model_prefix` (§1) is the namespace its models are
requested under. A row carries both names: `gateway_model` is `model_prefix` +
the vendor's slug, what clients list and request, and `upstream_model` is the
bare slug, what the vendor is sent. With the prefix `chatgpt/`, the vendor's
`gpt-6-luna` is advertised and requested as `chatgpt/gpt-6-luna`, and the
resolver (§4) matches on the effective public name (equal to the stored
`gateway_model` for the native prefix, §11.2) and sets the target's
`ProviderModel` to the second. The prefix is applied wherever rows are written: to the creation seed, to
every discovery, and on a PATCH that carries `model_prefix`, which **re-labels the
existing rows** without asking the vendor again. Re-sending the stored prefix
repairs rows a failed re-label left behind. Two rows whose labelled ids collide
keep only the first.

Two behaviours to know:

- With a prefix set, the bare vendor id is **not** served by that account.
  Different prefixes are also how a user keeps two accounts that offer the same
  model both reachable. The prefix above is the account's **native** one; an
  API token can be given a different one, or none, per account (§11.1).
- On the native-passthrough path (an OpenAI subscription's or an OpenAI api-key
  account's `/v1/responses`, §4.2, or an Anthropic api-key or subscription
  account's `/v1/messages`, §4.1) the gateway rewrites the request's `model`
  field to the bare slug (the Anthropic subscription's relay additionally
  injects the Claude-Code system block, which does not touch `model`, and all
  four relays (`vendor_openai_subscription`, `vendor_openai`, and `vendor_anthropic`, which serves both the Anthropic api-key and subscription relays)
  remove replayed reasoning/thinking the vendor cannot read and may retry
  once, which touch neither `model` nor the echo: [provider-switch sanitizing](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)). The vendor's response is relayed verbatim and there is
  no response-side rewrite, so its `model` field echoes the **bare** slug, not
  the prefixed name the client asked for. A recorded usage event keeps the
  requested (prefixed) name as its model and the bare slug as the provider
  model.

### 6.6 The `client_version` knob

The Codex catalog request names a Codex app version, and the ChatGPT backend
**hides every model whose `minimal_client_version` exceeds it**. The version
sent is the system setting `vendor_openai_codex_client_version`, default
`26.930.61225` (the version the confirmed request used). A stale value does not
fail — it quietly leaves new models out of the catalog, so a model OpenAI has
shipped never shows up in the portal. **The setting must be raised whenever
OpenAI ships a newer Codex app** (System settings, no redeploy; blank resets to
the default; the next refresh uses it). The default will age, and the gateway
cannot tell that a model is missing, because the backend simply omits it from the
answer; the remedy is to raise the setting to the current Codex app version and
refresh again. Both the hiding rule and the default are VERIFY-LIVE, and the upkeep is
tracked in [Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks).
The setting is read by `portal.Service` at discovery time, never by the
resolver, so it needs no cache (§7).

### 6.7 Where an account's models show up

Every listing reads **one** source, `ownVendorAccountModels` (the name
predates sharing; the set is no longer owner-only): the **active** vendor accounts the
principal can **route to**, its own and then the ones shared with it
(`VendorAccountsForRouting`, §4.6, the very enumerator the resolver routes by), and
their rows that the principal's **token may use** (§11) — each named under the token's
effective prefix — behind the master flag (and, for a `subscription` account, the
`vendor_subscriptions_enabled` switch, §7), for a principal with an identity (a user,
or a service token with a service id) and fail-open per account. (That fail-open is the listing's: for the **generated Claude alias
derivation** an unreadable account, like a failed read of the principal's own accounts, makes the vendor
set incomplete and yields no generated aliases at all, fail-closed, because its
vendor-shadow exclusion needs the whole set; see
[Routing and Model Selection §2.4](routing-and-model-selection.md#24-generated-claude-model-aliases).) The owner's interactive portal session carries the owner's stored chat-session policy
(§11.4; unset means `all: true` plus groups, so all of its **own** accounts), so the
table below describes what a session sees of them (a shared account only when that policy
names it, §11); a session call that names a run-as token in `X-OP-Run-As-Token` sees what
that token's policy grants instead; an API token sees the subset, and the names, its
policy grants. A
shared account the grant lets the principal reach is advertised only to a token whose
policy names it. A failure of the **shared** arm alone is not an incomplete set: it is
the routable set, the one the resolver uses in that same window. What
the listings advertise and what the dashboard shows therefore cannot drift, and a
vendor model is never subject to the gateway-wide hidden/locked suppression,
which applies to self-hosted models.

| Surface | Vendor models of the accounts the caller can route to |
|---|---|
| `GET /v1/models`, `/openai/v1/models`, `/anthropic/v1/models`, `/api/v1/models`, `/openai/api/v1/models` | Listed under the prefixed name, per dialect the account serves (the served-flavor matrix of §4: the OpenAI subscription only under `openai`). A **decision model** of an OpenAI api-key account (`gpt-6-luna`) keeps its chat dialects and is **also** listed under the `decisions` flavor (`vendorModelServedFlavors`), so `GET /v1/systemone/models` offers it and its `decision` and `decision_openai` flags are both true (`overlayVendorDecisionFlags`). When a self-hosted model shares the name, the vendor flags are ORed into the listing and into the redirect offering, so the listing and the unknown-model redirect agree; the redirect's vendor candidates are guarded to the decisions flavor with exactly `[any_decision]` (`addVendorDecisionCandidates`), the one request the resolver serves from a vendor account. An OpenAI **subscription** account's `gpt-6-luna` is listed under `decisions` the same way, but only for a token with `decisions_emulation` on an account with `decision_emulation` (`routing.IsVendorDecisionEmulationModel`, §4.2, *Subscription decision emulation*). A vendor-only model has no `context_size`, so `/v1/models` lists it without `context_length` and `/api/v1/models` with `max_context_length: 0`. |
| Portal chat picker and a regular user's **Models** page | Listed. |
| **Dashboard "Live Model Routes"** (`GET /api/portal/dashboard`) | Listed, one row per model: the prefixed name, the vendor as provider, the account's name as host, status `active`. A vendor model has no server, so its row id is the account id plus the model; the portal keys rows by that id because two accounts may share a name and a model. |
| **Admin Models management** (`ManageModels`, the admin view of the Models page) | **Not listed — deliberately.** It shows the system's real models, and a vendor model is one principal's own, not something an operator manages for the system. |
| A **personal** account of another user, a shared account the caller is not provisioned into (or one that is paused, lowered or in no resource group), a shared account the caller's token does not name, or a disabled / `needs_reconnect` account | Never. |
| A `subscription` account while `vendor_subscriptions_enabled` is off | Never on any row above (the account is kept, and listed again once the switch is back on); its `api_key` siblings are unaffected. The listing reads the same switch as the resolver's skip (§4), from one settings read together with the master flag, and the skip also drops the account's models from the generated-alias vendor-shadow set. |

**Groups.** The same source also lists the token's **vendor account groups** (§12.1): for each active
group the token uses, one entry per usable member (reachable, of the group's vendor, active,
subscriptions switch on) with that member's models relabeled to `group prefix + upstream_model`
(`advertisedVendorGroupModels`, the listing's group step; `advertisedVendorAccountModels` calls it
first). A group therefore advertises the **union** of its usable members' models, under the union of
the dialects they serve. Thresholds and cooldowns do **not** affect the listing: they decide which
member serves, not whether the name exists. Groups come first because the resolver tries them before
any single account, so a group name shadows the same name of its own members. The dashboard's live
routes and the model pickers show a group model once, under the group.

A name several accounts serve is advertised under the **union** of the dialects they
serve it on (the resolver picks an account per name **and** dialect, §4.6), so a name
whose first account is openai-only stays advertised, and routable, on the anthropic
dialect through a later both-dialect account.

The asymmetry is intended and worth stating, because it can read as a bug: an
admin who connects an account sees its models on their own Dashboard, in the
chat picker and in `/v1/models`, but not on the Models management page. The
account's own detail view lists all its rows with the vendor's display name and
the id clients request, and carries the refresh button.

## 7. Feature flag and routing mode

Six system settings govern the feature (all read from the `system_settings`
store). The **resolver** reads the first three (the master flag, the subscriptions
switch and the routing mode) each through its own cached accessor
(`vendorEnabledCache`, `vendorSubscriptionsEnabledCache`, `vendorRoutingModeCache`),
**invalidated on the settings PUT** whenever it carries any of those keys
(`invalidateVendorSettingsCache`), so a portal toggle takes effect on the next
resolve; the accessors' short TTL (~5 s, `vendorSettingsCacheTTL`) only bounds an
**out-of-band** change, such as a direct database edit. `portal.Service` (the CRUD
and connect gates, the model-listing overlay and the discovery client version)
reads them uncached, so a PUT is visible on its very next call (the two sharing
switches' per-request decision reads are the exception, cached and dropped on every
settings write; see below):

| Setting | Values | Default | Effect |
|---|---|---|---|
| `vendor_accounts_enabled` | bool | **off** | The **master** flag. When off: the "Anbieter" nav item is hidden, the CRUD/connect/test-connection endpoints answer `409 vendor_accounts.module_disabled`, and the resolver's vendor branch and the model-listing overlay are no-ops. |
| `vendor_subscriptions_enabled` | bool | **on** (opt-out) | Gates **only** `auth_type = subscription` accounts, strictly narrower than the master flag (it only matters while the module is on, and it never affects an `api_key` account). When off: creating a subscription account and every connect flow answer `409 vendor_accounts.subscriptions_disabled`; existing subscription accounts are **kept** but stop routing and are dropped from every listing (the resolver and the listing move in lock-step, §4, §6.7); the portal Anbieter page flags each one as currently unusable. Default on, and an absent, blank or unparseable value, or an unreadable settings store, reads as **on**. Detail below. |
| `vendor_account_routing_mode` | `vendor_first` \| `fallback_only` | `vendor_first` | Precedence between the vendor accounts a caller can route to (its own and the ones shared with it) and the self-hosted routes. `vendor_first`: a vendor account wins when it serves the requested model. `fallback_only`: a vendor account is used only when no self-hosted route exists. |
| `vendor_openai_codex_client_version` | version string | `26.930.61225` | The Codex `client_version` the OpenAI **subscription** model discovery sends (§6.6). The ChatGPT backend **hides every model whose `minimal_client_version` exceeds it**, so a stale value silently hides new models: **raise it when OpenAI ships a newer Codex app** (System settings, no redeploy). Blank resets to the built-in default (`vendorauth.CodexModelsClientVersionDefault`); a malformed value is a `400 system.vendor_openai_codex_client_version_invalid`. Read only by `portal.Service` (never the resolver), so it has no cache. VERIFY-LIVE. |
| `vendor_account_sharing_enabled` | bool | **off** | The **sharing master** switch (opt-in, **fails closed**: an absent, blank or unparseable value, or an unreadable settings store, reads as off). Off: `share_level` is **ignored** by routing, the listings and every gate, so every account behaves personal (its *effective* level is `none`); the share-level, management-group and resource-group endpoints answer `409 vendor_accounts.sharing_disabled`; the Groups UI hides the `can_manage_vendor_accounts` column and the Anbieter page the sharing controls. A **pause, not an un-share**: nothing stored (level, root, links) is touched, so switching it back on honours the stored level again. Meaningful only while `vendor_accounts_enabled` is on (the module flag answers first). |
| `vendor_subscription_sharing_enabled` | bool | **off** | Whether **subscription** accounts may be shared at all (§10); subordinate to the master switch (the effective condition is the AND of both). Off: *raising* a subscription account answers `409 vendor_accounts.subscription_sharing_disabled`, and an already-shared subscription account stops granting (the grant's live predicate asks it, the one place it bites on an existing link). Lowering is never refused. Fails closed like the master switch. |

**`vendor_subscriptions_enabled` in detail.** It is the one **opt-out** setting of the
set, the narrowest, and it can only restrict further inside an enabled module. Only an
explicit `false` turns it off. While it is off:

- **Create and connect are refused.** `CreateVendorAccount` with
  `auth_type = subscription` and every connect method (token import, code-paste
  begin/complete, device begin/poll, all of which run through one gate) answer
  `409 vendor_accounts.subscriptions_disabled`, and nothing is stored. The check is
  deliberately late so that it masks no other answer: after the master flag, the
  owner authorization and the subscription-only check on a connect (a stranger or an
  unknown id is still `404`, an `api_key` account still `400 not_subscription`), and
  after request validation on a create (a preset vendor asked for a `subscription` is
  still `400 auth_type_invalid`).
- **Existing accounts are kept but inert.** Nothing is deleted or changed, and there
  is no schema change or migration (the setting is one more `system_settings` key), so
  switching it back on restores every account as it was. The resolver skips them (§4)
  and the listing overlay leaves them out (§6.7), reading the same switch, so no model
  is advertised that cannot be routed.
- **The portal says so.** The Anbieter page marks each subscription account with a
  notice that it cannot currently be used. The notice is render-only and reads
  `subscriptions_enabled` from the probe below; viewing, renaming and deleting an
  account stay available (§8). The page also stops inviting the actions the
  backend would refuse: the create form disables the Subscription auth-type option
  (with an inline reason) and never submits a subscription create, and a blocked
  account's connect/reconnect panel is hidden — so a models-refresh outcome also
  drops its "reconnect via that panel" hint, which would otherwise point at a
  control that is not on the page.

**Fail direction.** The master flag fails **closed** (an unreadable store reads as
off). This switch fails **open**: an unreadable settings store, or an absent, blank or
unparseable value, reads as on, in the portal, in the resolver's accessor (a resolver
built without one allows subscriptions) and in the settings read-back, so a transient
read error can never silently take an operator's subscription accounts out of service.
The price is the mirror image of the master flag's cache tail: because the resolver
reads the switch through a 5 s cache (`vendorSettingsCacheTTL`) and a read that fails
is cached as on, a failed read right after an operator turned subscriptions off can
keep the resolver routing them for up to ~5 s, until the next successful read
reflects off. Create, connect and the listing read it uncached through
`portal.Service`, so they see an off on their very next call (a failed read there is
likewise treated as on).

**What "off" does not stop.** Turning subscriptions off blocks inference routing,
model advertising, create and connect, and nothing else. The **test connection**,
**model refresh** and **usage refresh** on an *existing* subscription account (§8)
are not gated by it: each still opens the stored OAuth credential and sends it to
the vendor, and a refresh may renew and so rotate the stored token set (§3.4). That
includes the owner's explicit clicks and also the automatic, TTL-throttled usage
pull that fires, with no click, whenever an OpenAI subscription account's detail
page is opened (§5.5). "Off" is therefore not "the gateway never contacts the
vendor's subscription endpoints". An operator who needs that turns the master flag
off (which blocks those actions too) or deletes the account.

**The two sharing switches in detail.** Both follow the settings plumbing of the
others (schemaless `system_settings`, a pointer field on the PUT where an omitted or
`null` value keeps the stored one, an always-present boolean on the GET, invalidation
on a PUT that carries either key) and both fail **closed**, the opposite of
`vendor_subscriptions_enabled`: a transient read error never turns sharing on. They are
read in three places, through two kinds of read. The **guard** of every share,
management-group and resource-group method (`requireVendorAccountSharingEnabled`, module
flag first, so a disabled module answers `vendor_accounts.module_disabled` and not the
sharing code) uses the `portal.Service` accessors (`VendorAccountSharingEnabled`,
`VendorSubscriptionSharingEnabled`), which hit the settings store on every call,
**uncached** (a full-table `SELECT`): it runs once per request on a rare write path, and
an admin acting right after a flip is told the truth. The two **decisions** that run per
request or per account, the *effective* level every gate and listing reads
(`effectiveVendorAccountShareLevel`) and the routing grant (§4.6, which also reads the
subscription switch), read the switches through **one 5 s invalidatable cache** in
`portal.Service` (`vendorAccountSharingEnabledCached`,
`vendorSubscriptionSharingEnabledCached`; one settings read per window serves both
switches). It is the same mechanism as the gateway's other vendor-flag caches (the
shared `ttlcache.Cache`, the generic behind `settingCache`), it is dropped after **every**
settings write (`persistSystemSettings`, so a portal toggle in either direction is seen on
the very next decision), and the TTL only bounds an **out-of-band** change such as a
direct database edit. It fails **closed** exactly like the accessors: an unreadable or
missing settings store reads as both switches off for that call, and a failed read is
**not retained** (the next call reads again), so an outage is never pinned for a TTL
window. The raw accessors stay uncached on purpose: the guards and the probe that read
them run once per request on a rare path, and an admin acting right after a flip is told
the truth. The gateway's resolver accessors cache only the other three vendor flags;
it holds no cache of the sharing switches. The grant's remaining per-request cost when
sharing is on is its structural reads, not the switches ([Risks
§11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

The frontend reads the switches through a portal-scoped
`GET /api/portal/vendor-accounts/enabled` (`{module_enabled, subscriptions_enabled,
sharing_enabled, subscription_sharing_enabled}`, readable by any user even while the
module is off — it exists to let the shell show or hide the nav item, the Anbieter page
flag inert subscription accounts, and the Anbieter page and the resource-group manager
hide the sharing controls that would answer `409`, without granting the system-scoped
settings read; it returns only those **four** booleans, the two sharing ones as stored
and read fresh from the raw accessors). `subscription_sharing_enabled` is
`vendor_subscription_sharing_enabled`: the Anbieter page does not offer the raise to
`shared` of a **subscription** account while it is off (the backend would answer
`409 vendor_accounts.subscription_sharing_disabled`), exactly as it hides every raise
while `sharing_enabled` is off, and an api-key account, lowering and an already-shared
account are not affected. It is mirrored on the same footing as `sharing_enabled`:
absent from a response means off. The probe is the NetBird/certificates `/enabled`
pattern again, mirroring the NetBird/certificates `/enabled` endpoints. The exact-path route wins
over the `{id}` subtree because account ids are always `va_`-prefixed.

The same master flag gates the **model-listing owner overlay** and the dashboard
rows that carry an account's models (§6.7); for a subscription account the
subscriptions switch gates them too.

A further system setting, `anthropic_prompt_caching_enabled` (bool, **off**,
experimental), is not part of the vendor-account policy but applies to its Anthropic
targets: it lets the translate path place prompt-cache breakpoints. Like the first
three it is read on the hot path through a TTL cache that is invalidated on a PUT
that carries the key, but through its **own** gateway-side cache
(`anthropicPromptCachingEnabledCached`, 5 s), separate from the resolver's
vendor-settings cache (see *Translate prompt caching* in §4.1).

## 8. Authorization by share level

The HTTP handlers gate on the standard web scope (`gateway:use`); per-object
authorization happens **in `portal.Service`**, by the account's share level (§1.1).
Three kinds of principal can touch an account:

- the **owner**: `owner_user_id` equals the principal, at every level;
- a **co-manager (CM)**: an owner or co-manager holding `can_manage_vendor_accounts` of
  an admin group the account is assigned to (`vendor_account_admin_groups`), while the
  account is `shared` or `full`. It is the **intersection** of the account's management
  groups with `vendorAccountManageGroupIDs(principal)`, both read live, so
  un-assigning the group or demoting the co-manager revokes the reach on the very next
  call;
- a **member**: a principal provisioned into a resource group that contains the account.
  A member may *read* a minimal view (§8.2) and *use* the account once a token opts in
  (§11); it never operates it, and a write it attempts is a `403`, not a `404` (§8.1).

**System scope stays read-only and never bypasses a write.** It may read any account
(`GetVendorAccount`, the management view), but it lists only its own, and on an account that is
not its own, every write and every call that opens or acts on the sealed credential (the
connection test, the model refresh, the usage refresh) treats it as a stranger: those calls send the owner's
credential upstream, so they are authorized like a write, not like a metadata read.

### 8.1 The matrix

| Operation | `none` | `shared` | `full` |
|---|---|---|---|
| **Read** (key-free DTO) | owner, system scope | owner, CM, member (minimal view), system scope | owner, CM, member (minimal view), system scope |
| **Use** via a resource group plus a token opt-in | owner | owner, member | owner, member (a CM too, once provisioned and opted in) |
| **Operate**: status, model prefix, rename, connection test, model refresh, usage refresh | owner | owner, CM (¹) | owner, CM (¹) |
| **Price, cost report and cost limits** (`.../price`, `.../costs`, `.../limits`, §5.6, §5.7) | owner | owner, CM | owner, CM |
| **Credential**: connect, reconnect, device connect, import, set or change the api key | owner | owner | owner, CM |
| **Management-group assignment**; resource-group link | not available | owner | owner, CM |
| **Delete** | owner | owner | owner, CM |
| **Raise** (`none` to `shared` to `full`) | owner and admin | owner and admin | nobody (already the top) |
| **Lower** | not available | owner | owner, CM |
| **Answer to a write the caller may not perform** | `404` for everyone (only the owner writes) | `403` for a CM or a member (they can read it), `404` for everyone else | `403` for a member, or a CM attempting a raise, `404` for everyone else |

(¹) **Subscription operate-op caveat.** For a **subscription** account the operate
calls that open the sealed OAuth token set, the **connection test, the model refresh
and the usage refresh**, are **owner-only even at `shared`**: the two refreshes renew an
expired access token through the gateway's refresher, which persists the rotated
**single-use** refresh token (and can trip the account-wide `needs_reconnect`), and a CM
may not do that to the owner's token (the test only opens the set and renews nothing,
but it is listed with the other two and the rule covers it). A CM keeps status, model
prefix and rename on a subscription account. The rule is
`requireOwnerForSubscriptionOperate`, run **after** the operate gate by every call that
opens a subscription's token set (a further token-rotating operation joins the rule by
calling it too); it tests the account's **auth type, not its level**, so it fails
closed whatever level a stored row claims. An api-key account has no token to rotate:
the owner and a CM both pass.

So **`full` is complete owner-equivalent delegation**: a CM may do everything the owner
can, the credential, the group and resource-group assignment, the delete and the
lowering, except **raise**, which happens at `none` or `shared`, where a CM has no
management reach. The owner's control is structural: they own the record, chose the
level and can always lower it.

Notes on how the matrix is enforced:

- **Two denials, on purpose.** An operation the caller may not perform is answered
  `404 vendor_account.not_found` when the caller has no business knowing the account
  exists (a stranger, system scope on a write, a co-manager without the flag, a principal
  with no user identity, an account whose level was lowered or whose sharing is paused:
  indistinguishable from an unknown id, the no-existence-leak rule), and
  `403 vendor_account.forbidden` when the caller **can already see** the account, a CM of
  a `shared` or `full` one or a **member** of it (reading it through a resource group, §8.2),
  and the operation is simply not theirs (a credential call, the delete or an assignment
  at `shared`, a raise, a token-opening call on a subscription, and for a member every
  write): "not found" would be a lie to them. This is a deliberate departure from the
  servers' posture, where every object-level denial is a `404` (`server.forbidden` is only
  a create or a field the caller may not set).
- **The member's `403` opens no existence oracle.** Both write gates ask it **last**, after
  the owner and CM checks (so a CM keeps the answer it always had), and only through
  `isMemberOfSharedVendorAccount`, **the very predicate the read gate discloses the
  account by** (§8.2). So the `403` reaches exactly the principals who can already read
  the account and nobody else: a stranger, a principal with no user identity (a service
  provisioned into the group included), system scope that is no member, an account at
  `none` or an unrecognised level, the master sharing switch off, a subscription account
  without subscription sharing, an account in no resource group and a principal
  provisioned into none of them all keep the `404`. A store error while deciding
  membership fails the call with that error: it is never read as a grant, and it does not
  fall back to a `404` that would hide the outage. A regression test states the property
  directly (every `403` of either gate is a principal whose read of the account
  succeeds).
- **The gates.** There is a read gate (`authorizeVendorAccountRead`, which returns the
  viewer's tier, §8.2) and three write gates: **operate**
  (`authorizeVendorAccountOperate`: the owner, or a CM at `shared`/`full`), **credential**
  (`authorizeVendorAccountCredential`: the owner, or a CM at `full`; also the gate of
  the connect calls, the delete, the lowering and the management-group assignment; both
  turn a member away with the `403` above) and
  **raise** (`authorizeVendorAccountRaise`: the owner who is a current admin). The two
  resource-group link paths differ: the owner's self-service is owner-only at `shared`
  and `full` (a CM links through the other path), and the resource-group manager's side
  is the operate gate plus the `full`-only restriction plus matching roots, so an owner
  who also manages the group still links a `shared` account through their own
  self-service, not through the group.
- **PATCH is field-level and deny by default.** `name`, `status` and `model_prefix`
  take the operate gate; **every other field**, `api_key` and any credential- or
  endpoint-sensitive one, takes the credential gate, and a body that mixes both takes the
  stricter. The allowlist is one function (`isVendorAccountPatchOperateField`) and there
  is deliberately no list of "credential fields", because a list of what is sensitive is
  what an overlooked field falls out of; the body is walked by reflection, so a field
  added to the request later is credential-gated until someone edits the allowlist, and
  a test restates it literally. The decision depends only on which fields are *present*,
  never on their values (an `api_key` is not knowable without opening the sealed one),
  so a client that round-trips `base_url` or `auth_type` takes the credential gate even
  though they are create-only: a change to either is `400 vendor_account.field_immutable`,
  answered after the gate so it confirms nothing to a stranger. The credential-gated
  methods are enumerated, not illustrative: import, begin and complete connect, device
  begin and poll, `api_key` set, change and clear, delete, lowering and the
  management-group assignment.
- **An operate-only PATCH never writes a credential column.** It writes only the columns
  it names plus `updated_at` (`UpdateVendorAccountOperateFields`, in every store
  driver), because the load-modify-write is not atomic and a full-row write would carry
  the credential columns of a stale copy back over the owner's concurrent key rotation,
  a dispatch-time refresh-token rotation or the `needs_reconnect` flip, writing a
  credential without passing the credential gate. A PATCH that takes the credential gate
  still rewrites the whole row ([Risks
  §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).
- **Raise and the first groups are owner and admin; lowering needs only ownership.**
  Every management-group set must keep **at least one** group while the account is
  shared (an empty set is rejected). A lowering needs only ownership at `shared` (an
  owner can un-share even after losing the admin role) or owner-or-CM at `full`.
- **The effective level and the master pause.** Every decision that lets a **non-owner**
  through on the strength of the share level reads the *effective* level, `none` while
  `vendor_account_sharing_enabled` is off (§7): a CM then reads, operates and deletes
  nothing, the management arm of the list is empty, and only the owner can act. The DTO
  keeps reporting the **stored** level, because the pause is a global switch and not a
  property of the account. A delete is not a sharing endpoint, so the sharing switch does
  not *refuse* it, but the credential gate reads the effective level.
- **Response hygiene.** Every CM-reachable operate endpoint (test, refresh) answers with
  fixed English phrases and scrubs its result and error payloads of any api key, access
  token or refresh token (`scrubCredential` on the test's `detail`), so a CM never sees
  the raw secret even in an echoed upstream error. A regression test plants secrets on
  every channel (the stored credential, a raw upstream error, vendor-listed model names,
  an unreadable stored value) and drives each endpoint as a CM and as the owner.
- **Management is not usage** (§4.6): a CM who is not provisioned into a containing
  resource group can read and operate but cannot route through the account.
- **Who sets which vendor cost limit** (§5.7). The account's `per_user` and `total` caps
  (`GET`/`PUT .../limits`) take the price's gate (`authorizeVendorAccountPrice`: the read
  gate, then operate): the owner, or a CM of a `shared` or `full` account, also on a
  subscription account, since the limits open no credential. A member who can only use the
  account gets `403 vendor_account.forbidden`, a stranger `404`. The admin vendor budget of
  a user or service is not an account operation: it rides the principal limits, whose gates
  are [Security §12](security-auth-rbac.md#12-delegated--resource-scoped-authorization).
  Anyone reads their own applicable limits (`GET /api/portal/me/vendor-limits`); a
  member sees an account total's figures only when the owner shares usage with members.

### 8.2 What each viewer reads

The account DTO is rendered **for the viewer**, widest tier first (so a CM who is also
provisioned into the account's group reads the management view):

- **Management view**: the owner, a CM of a `shared` or `full` account (by its effective
  level) and system scope. Every field, the share fields filled, `is_owner` the viewer's
  own and `shared_by` the owner's display name for a non-owner, **and still no secret**:
  the DTO has no secret field to hand out by mistake, and a test pins its field set to an
  explicit credential-free allowlist.
- **Member view**: a principal that can only **route** to the account through a resource
  group. Built **from an allowlist, deny by default** (`memberVendorAccountDTO`, from
  nothing, never by blanking the management DTO): `id`, `vendor`, `auth_type`, `name`,
  `status`, `model_prefix`, `models` (each only the gateway name, the dialect and the
  display name), the two credential booleans, `is_owner: false` and `shared_by`, plus
  the opt-in flag `share_usage_with_members` (the account's actual value, so a member
  who sees usage never reads a false flag) and, **only when it is on**, `usage` (the
  owner's rate-limit and spend figures; see the usage opt-in in §1.3, which also
  unlocks the Claude Code and Codex figures, §4.1 *Anthropic subscription Messages passthrough*, compatibility-and-inference §9.5). **Withheld**: `share_level`, `admin_groups`,
  `system_group_id` and `system_group_name` (who manages the account and where it is
  rooted), `base_url` (where the owner's key is sent), `usage` without that opt-in,
  each model's `upstream_model` and the timestamps. One builder renders it for both the single read
  and the member-only rows of the list, so the two cannot differ.
- **Nothing**: everyone else, the same `404`.

A member's read needs **reach**, not the opt-in (`isMemberOfSharedVendorAccount`): the
account is `shared` or `full` by its effective level, a subscription account needs
subscription sharing, and the principal is provisioned into a resource group containing
it, the same predicate the list's member rows use. The opt-in gates *using* an account;
reading is how a member finds an account to opt into. A principal without a user
identity is never a member of the management page, even a service provisioned into the
group; a store error while deciding reach fails the read, never grants it.

### 8.3 Related rules

The `vendor_subscriptions_enabled` switch (§7) is an operator-wide gate, not an
authorization rule: it narrows what a subscription account may do (create, connect,
serve, be listed) but never who may reach it, and it leaves an owner's view, rename and
delete of an existing account, and the three vendor-contacting actions above, as they
are. A token's vendor-access policy (§11) narrows reach further, never widens it: it can
name only accounts the token's principal can reach, and a stale id matches nothing. The
Activity list follows the account's read rule for the account's **name**: a usage row
carries its `account_id` for every viewer, but the transient `account_name` is resolved
only for a viewer who may read the account (the owner, a CM of a shared or full account,
a member that can route to it, or a system admin) and stays empty for anyone else
([Telemetry §8.4.1](telemetry-usage-observability.md#841-the-usage-event)).

## 9. Secrets at rest

Credentials reuse the repo-wide secret envelope verbatim — no new key, no new
mechanism ([ADR-007](../09-architecture-decisions.md#adr-007--secrets-at-rest-the-encplain-scheme)):

- The `api_key` and `oauth_tokens` columns are **sealed** with
  `capture.SealSecret` **before** the store write, and opened with
  `capture.OpenSecret` at the cipher-holding dispatch edge **and, for the explicit
  test-connection (§3.5), model refresh (§6.3) and usage refresh (§5.5) run by the owner
  or, on an api-key account, a CM, inside `portal.Service`**
  (`checkVendorAccount`, `RefreshVendorAccountModels`).
  On those paths the opened value goes only to the vendor's own validation,
  model-listing or (OpenAI subscription) usage URL: it is never returned, logged or echoed in a verdict's or a
  refresh's `detail`. Likewise a token import probes the plaintext access token
  the user just submitted, before it is sealed. A refresh re-seals in place.
- The read-back DTO exposes **presence only** (`api_key_set`,
  `subscription_connected`), never the value, for **every** viewer: the owner, a CM and
  a member alike. A borrower never sees or opens the credential: dispatch is
  owner-agnostic and opens it only at the dispatch edge (§4.6). PATCH uses the keep/clear/replace
  `*string` sentinel (nil = keep, `""` = clear, value = replace + reseal), exactly
  as `applications.api_token` does.
- The **subscription path requires `OP_AI_GATEWAY_CAPTURE_ENCRYPTION_KEY`**: the
  OAuth token set is a decryptable secret at rest, so a keyless disk-backed store
  rejects the write (`capture.ErrKeyRequired`, surfaced as
  `vendor_account.connect_key_required` on connect and
  `vendor_account.api_key_key_required` on an API key), consistent with the
  secret-at-rest rule. A memory/volatile store needs no key.

## 10. ToS, experimental status, and VERIFY-LIVE

The subscription path is built **for internal testing with the operator's own
account**, as an explicitly experimental, flag-gated, disable-able capability. It
must never be presented as a supported, multi-tenant production capability. The
reasons are recorded deliberately, not in denial of them
([ADR-049](../09-architecture-decisions.md#adr-049--vendor-accounts-are-a-first-class-entity-the-subscription-oauth-path-is-experimental-and-tos-restricted),
[Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)):

- **It is against both vendors' consumer Terms.** Reusing consumer-subscription
  OAuth tokens for inference through a third-party gateway violates the consumer
  Terms, and **Anthropic enforces it server-side** (the credential is authorized
  only for use with Claude Code; the forced `You are Claude Code` system block).
  The feature must degrade gracefully when a vendor blocks or changes behavior.
- **Sharing a subscription is the most exposed thing the feature can do, so it is
  capped and separately gated.** A subscription account may be raised to `shared`
  **but never to `full`**: its OAuth credential stays strictly owner-only (connect,
  reconnect, device connect and the token set never reach a CM). Raising one needs
  `vendor_subscription_sharing_enabled` (default **off**, subordinate to the sharing
  master switch, §7), and the same switch gates an existing shared subscription's
  grant. Even at `shared`, the operate calls that open the token set (the connection
  test, the model refresh, the usage refresh) are owner-only (§8.1), so no CM can
  rotate the owner's single-use refresh token or trip an account-wide
  `needs_reconnect`. Borrowers spend the **owner's** rate-limit windows and credits, and
  the usage snapshot (§5) stays one per account, mixing borrowers. None of this makes
  the subscription path a supported multi-tenant capability: it stays built for internal
  testing with the operator's own account, and the whole of sharing is off by default
  ([ADR-060](../09-architecture-decisions.md#adr-060--shared-vendor-accounts-a-tiered-share-level-a-pure-routing-grant-authorization-by-level-and-a-per-account-opt-in)).
- **Every subscription constant is reverse-engineered and VERIFY-LIVE.** Each
  endpoint (including the two subscription credential-validation probes, §3.5, the
  two subscription model-list endpoints, §6.1, and the ChatGPT usage endpoint,
  §5.2),
  client id, redirect URI, scope, beta header, device-code path, token-claim name,
  masquerade requirement (including the passthrough's injected block and merged
  `anthropic-beta`, §4.1), serving host, request/refresh body encoding, and the
  rate-limit response-header names can change without notice.
  They are confined to `internal/vendorauth/constants.go` and the resolver's
  dispatch literals (routing cannot import `vendorauth`), all marked VERIFY-LIVE,
  and all parsing is tolerant (prefix-matched, fail-open). One value is further
  along than the rest: the Codex model-catalog request (URL, headers, response
  shape) is **live-confirmed**, an operator having run it and received the real
  catalog. That confirms the request as sent, not the backend's stability, and
  the `client_version` hiding rule and its default, as well as whether Anthropic
  serves a consumer bearer a model list, stay VERIFY-LIVE.
- **The static model seed is a fallback guess, and the OpenAI set in it depends
  on the auth type.** The curated set (`internal/portal/vendor_catalog.go`) is
  written when an account is created, keyed by vendor **and** auth type, and is
  what the account serves until discovery (§6) replaces it: an `api_key` account
  until its first refresh, a subscription account when no discovery could be had
  at connect, and an Anthropic subscription account for as long as that vendor's
  consumer-bearer listing stays unconfirmed. An OpenAI **`api_key`** account talks
  to `api.openai.com` and gets the full set (`gpt-5`, `gpt-5-mini`, `gpt-4.1`,
  `o3`, and `gpt-6-luna`, the OpenAI Decisions model of §4.2). An OpenAI **subscription** account is served by the Codex ChatGPT
  backend, which, as far as is known, does not serve `gpt-4.1` or `o3`; it is
  therefore seeded with only `gpt-5` and `gpt-5-mini`, so a working credential is
  never paired with a model its backend is known to refuse — the auth-versus-model
  confusion that §3.5 exists to take apart. Anthropic's OAuth Messages path and
  its API key serve the same ids, so its set does not vary. The preset vendors, the
  OpenAI-compatible ones (§4.4) and native Gemini (§4.5), seed **empty**: discovery
  is their only source of models. Even the narrowed
  subscription set is unverified, and an account serves nothing its rows do not
  name — which is why the real catalog is discovered rather than kept here.
  **There is no backfill:** nothing rewrites existing catalogs at upgrade or in
  the background. An account created before discovery keeps its seeded rows until
  its owner refreshes the models or reconnects, so a subscription account created
  before the auth-type split still carries `gpt-4.1` and `o3` (which that backend
  rejects) until a successful discovery replaces them.
- **The Decisions path on api-key accounts is built from OpenAI's documentation and the SDK
  contract, not yet run live** ([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)).
  **Not verified:** a real OpenAI api-key account with `gpt-6-luna` through both `/v1/decisions`
  and `/v1/systemone`; the official OpenAI SDK against the vendor route; OpenAI's real error envelope
  on this endpoint (the gateway relays a passthrough error verbatim and normalizes a translated one by
  the shapes it knows); and whether the api-key `/v1/models` lists `gpt-6-luna` (which is why a refresh
  keeps the row, §6.3). The model id comes from the Codex catalog, which listed it (§6.1), and from
  OpenAI's own client calling the endpoint with an API key (§4.2).
- **Decision emulation adds classification traffic to the subscription's Terms exposure**
  ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380)). An opted-in subscription account answers `/v1/decisions` and `/v1/systemone` by asking its
  chat model for probabilities (§4.2, *Subscription decision emulation*): more automated, non-interactive traffic through a consumer
  subscription, on top of the exposure above. That is why the switch is **owner-only**, default off, needs the token's own opt-in too, and
  carries a portal help text that says so; and every answer is marked (`X-OP-Decision-Emulated: chat`, the usage row's `decision_emulated`),
  because its probabilities are the model's uncalibrated self-estimates, not a native decision read. **VERIFY-LIVE:** that the Codex backend
  accepts `text: {format: {type: "json_schema", ...}}` for `gpt-6-luna` (the shape Codex CLI's `--output-schema` sends, reverse-engineered
  and marked so in the Responses client); the shape of the answer text under it (the parser tolerates one code fence and nothing else); and
  the token accounting (the Responses usage is recorded as reported; no reasoning-token count reaches the answer).
- **Discovery needs a live credential and a high enough `client_version`.** An
  access token that is expired and cannot be renewed — no refresh token came with
  it, the vendor rejects the refresh token (the account then reads
  `needs_reconnect`), or the vendor is unreachable — cannot be asked, so the
  account keeps its old rows until its owner retries or reconnects. Separately,
  the Codex catalog silently omits models newer than the configured
  `client_version` (§6.6). Both degrade to "fewer models than the vendor offers",
  never to a wrong or emptied catalog.
- **Known behavioral gaps.** A 401 on an unexpired-but-revoked access token does
  not flip the account to `needs_reconnect` (only a refresh rejection does); a
  persist-failure after a refresh may keep a single-use refresh token, forcing a
  reconnect on the next request. Both are bounded by the token TTL and accepted.
  A third is **not** accepted but tracked, and narrowed: an operate-only PATCH now
  writes only its own columns (`UpdateVendorAccountOperateFields`), but a PATCH that
  carries the api key still rewrites the whole row, so an `api_key: ""` clear sent to
  a subscription account can write a stale `oauth_tokens` back; its fix is an api-key
  column writer (§3.4; [Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).
- **The OpenAI-compatible presets are the providers' own endpoints, but still
  VERIFY-LIVE data (§4.4).** Each preset's root, path prefix, key-probe endpoint and model-list
  shape was confirmed live on 2026-10-10: x.ai at `https://api.x.ai/v1`;
  OpenRouter at `https://openrouter.ai/api/v1` with its key endpoint `/v1/key`;
  the Kilo Gateway at `https://api.kilo.ai/api/gateway` with a public listing and
  no key endpoint; Gemini at `https://generativelanguage.googleapis.com/v1beta/openai`
  with `models/`-prefixed ids and a 400 on a wrong key (as for x.ai). The
  providers can still move any of it without notice. It all sits as data in
  `internal/routing/vendor_presets.go`, so a correction is an edit there, and a
  moved endpoint degrades to `unverifiable` or an unchanged catalog, never to a
  wrong one. The **owner-supplied base-URL** trust model is the one deliberate
  acceptance here: it applies to any preset account (OpenAI-compatible or native
  Gemini) whose owner supplies a root, which is required for Custom and an optional
  override for the named presets (x.ai, OpenRouter, Kilo, Google and `google_native`),
  and the root is not otherwise restricted beyond https, so the on-prem
  gateway can be pointed at any https host
  (server-side request forgery is accepted, with its limits,
  [Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).
- **Native Gemini was designed from documentation, without a live key, so its wire
  details are VERIFY-LIVE (§4.5).** The conservative choice in each case is what the
  code does today, and a wrong guess degrades to an upstream error or an unverifiable
  probe, not to a wrong answer:
  - whether the native endpoint accepts an API key sent as `Authorization: Bearer`
    (assumed not, so the key is sent as `x-goog-api-key` only, never as a Bearer
    token);
  - a wrong key may be answered with 400 `INVALID_ARGUMENT` or with 401
    (`ACCESS_TOKEN_TYPE_UNSUPPORTED`), which the uniform classification turns into
    `unverifiable` or `invalid` respectively (§3.5);
  - the exact shape of `/v1beta/models`, its default page size and the vocabulary of
    `supportedGenerationMethods` (the discovery filters on `generateContent`);
  - whether every model accepts `parametersJsonSchema` for tool schemas (the fallback
    would be the OpenAPI-subset `parameters` field), and whether an external image URL
    is accepted as `fileData` (else it is dropped);
  - streaming details: that `usageMetadata` is cumulative so the last one is kept,
    that function-call parts arrive whole, the shape of a mid-stream error frame and
    that `finishReason` is absent on partial chunks;
  - what Gemini 3 does with a history that carries no `thoughtSignature` (a
    cross-provider turn), a documented dummy-signature fallback versus failing, and
    which parallel function-call parts carry signatures;
  - per-model quirks that drive the conservative rendering: sampling parameters the
    newer models ignore or reject, a trailing `model` turn answered with a 400, and
    `thinkingLevel` versus `thinkingBudget` per model family (the family is sniffed
    from the model name).
- **The OpenRouter and Kilo usage endpoints are the least certain data in the
  registry (§5.2).** OpenRouter's `GET {base}/v1/key` is a documented endpoint, but
  its response shape was derived from the documentation and has not been confirmed
  against a live key, so the parser is tolerant (a field of the wrong type is
  skipped, a body with nothing usable is `unverifiable`) and the shape is marked
  REVERSE-ENGINEERED / VERIFY-LIVE. It reports the **key's** limit and usage, not
  the account's credit balance. Kilo's `GET {base}/profile/balance` is
  **undocumented**, read off Kilo's own client (which sends an OAuth access token),
  and it is not known whether the api-key type the gateway stores is accepted; the
  fetch is best effort and every failure degrades to the panel's empty-state line.
  Both sit as data in the registry (`UsageVia`, `UsagePath`), so a correction is an
  edit of the table and its test
  ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).
- **Single-process assumptions.** The pending-connect state (PKCE verifier/state
  and the device-code pending entry), the per-account refresh lock and the
  per-account model-write lock (§6.4) are all **in-process**: a gateway restart
  loses any connect in progress (the user starts it again), and a multi-replica
  deployment (the PostgreSQL driver) would break the refresh single-flight — two
  replicas could refresh one account concurrently and burn its single-use refresh
  token — and let a discovery and a prefix re-label undo each other. The feature is an operator-only experiment, so
  one gateway process is assumed.

**VERIFY-LIVE (subscription share).** The window reading a response's headers carry is assumed
to reflect the request **start** (`windowReadingAtStart`, §5.6); the Anthropic `7d` header shape
and the Codex `secondary` window headers are reverse-engineered like the usage endpoints, and a
vendor that changes them degrades the share to its `fallback_learned` / `manual` / `none` rows
without an error.

## 11. Per-token vendor access

An account is personal to its owner (§1) unless it is shared (§1.1), but in either case
**which API tokens may use it is the token's own decision**, made in the token editor:
by the owner for a user token, by whoever creates it for a service token. The
default is strict opt-in: a token reaches **no** vendor account until it is
granted one, so connecting an account never silently exposes it to every key the
owner has issued, a leaked or shared key cannot spend a subscription the
owner never meant it to reach, and **borrowing another owner's credential is always a
deliberate, named choice**, because `all: true` never covers a shared account (§11.1)
([ADR-050](../09-architecture-decisions.md#adr-050--vendor-account-access-is-a-per-token-opt-in-enforced-in-listing-and-routing-through-one-prefix-helper)).

### 11.1 The policy

The policy is the token's `vendor_access` (wire) / `vendor_provider_access`
(column, a JSON string on `api_tokens`, migration 85;
[Data Model](../reference/data-model.md#4-migration-history-129-migrations)):

```json
{ "all": false,
  "accounts": [
    { "account_id": "va_…" },
    { "account_id": "va_…", "prefix_override": { "enabled": true, "value": "work/" } }
  ],
  "include_groups": false,
  "groups": [
    { "group_id": "vag_…" },
    { "group_id": "vag_…", "prefix_override": { "enabled": true, "value": "" } }
  ] }
```

`include_groups` and `groups` extend the policy for **vendor account groups** (§12) in the same
JSON column; both are omitted from the wire when unset, and the tolerant decoder reads a stored row
without them as "no groups", so no migration was needed.

| Setting | Effect |
|---|---|
| **No policy** / `all: false` with an empty list | **No vendor access.** The default for every new token, and — because migration 85 adds the column with an empty default and backfills nothing — for every token that existed at upgrade. `""` is how it is stored. |
| `all: true` | Every **active** account the token's principal **owns**, **including accounts connected later**, each under its **own** `model_prefix`. The account list is ignored **for the principal's own accounts**. It **never covers a shared account**: an account shared with the principal is used only when an entry names it. |
| `all: false` + a list | Only the listed accounts, the principal's own or ones shared with it. Each entry may carry a **prefix override**. |
| `all: true` + an entry naming a **non-own** account | The entry is a live **opt-in to that shared account** and is validated like an `all: false` entry (an id the principal cannot reach is refused as an unknown one, so it is no longer stored inert). An entry naming an own account is ignored, as before sharing: all wins. |
| `prefix_override` `{enabled: true, value}` | The token sees that account's models under `value` **instead of** the account's `model_prefix`. |
| `prefix_override` with **`enabled: true` and an empty `value`** | The account's models are served under their **original vendor names, with no prefix** (`gpt-5` rather than `chatgpt/gpt-5`). This is a real, supported setting, not an unset field. |
| No `prefix_override`, or `enabled: false` | The account's own `model_prefix`. A stored override only counts while it is enabled, so an object with `enabled: false` is a switched-off override. |
| `groups` entry | The token uses that **vendor account group** under the group's `model_prefix`, or the entry's `prefix_override` (same shape and rules as an account's, an empty enabled value meaning no prefix). The group must be **owned** by the token's principal; a foreign, unknown or blank id, a repeated one and a malformed enabled override are `400 portal.token_vendor_access_invalid`. A group (or member) deleted after the grant simply matches nothing and never breaks token decode, listing or routing. |
| `all: true` + `include_groups: true` | Every **active** group the principal **owns**, groups created later included, each under its own `model_prefix`; an entry naming an own group is covered by the switch and ignored. |
| `include_groups` without `all` | Ignored (the token editor only offers it next to the "all" switch). A service owns no group, so for a service token neither field covers anything. |

An override value follows the account-prefix rule (§1: at most 64 bytes from
`A-Z a-z 0-9 - _ . ~ : / @ +`, no `..`); an enabled one that breaks it is refused at
save. Only **active** accounts are ever reachable — a `disabled` or
`needs_reconnect` account is neither listed nor routed whatever the policy says —
and the master flag (§7) still gates the whole feature, the subscriptions switch (§7)
the `subscription` accounts among them. The stored policy decodes
tolerantly: a blank or malformed value reads as the strict default and an entry
without an account id is dropped, so a bad row can never break token resolution or
open access. An account deleted after a grant leaves a stale id behind, which
simply matches nothing.

The token editor (portal, **Provider access** / "Anbieter-Zugriff") exposes it as
an "All providers (incl. future)" switch with a nested **"incl. groups"** checkbox (enabled only
while the switch is ticked), a checkbox per connected account and per vendor account group
and, for each ticked entry, an "Override prefix" toggle with a prefix field whose
hint states that empty means no prefix. Shared accounts are labelled with their
owner's name. Every usage editor loads the selected identity's usable accounts
([§4.7](#47-usage-selection-lists)); the service-token form passes its service ID,
on create and on edit (§11.6). The whole section is hidden while the
master flag is off, and the field is then left out of the request so an edit
cannot disturb a stored policy ([API surface: token vendor
access](../reference/api-surface.md#token-vendor-access)).

### 11.2 One helper, so a listed name is a routable name

The effective public name of a vendor model, for a given token, is
**`prefix + upstream_model`**. Both places that need it ask one function,
`routing.TokenVendorPrefix(token, account) → (prefix, allowed)`, which takes the whole
token because the own-versus-shared line depends on the token's principal
(`routing.TokenOwnsVendorAccount`: the account's owner is the token's user; a service
owns nothing), the one place that line is drawn, for routing, the listing and the
save-time check alike:

| Policy | Result for an account |
|---|---|
| `all: true`, the account is **owned** by the token's principal | allowed, the account's own `model_prefix` |
| `all: true`, a **shared** account the policy does not name | **denied** |
| listed (own or shared), no (or disabled) override | allowed, the account's own `model_prefix` |
| listed (own or shared), override enabled | allowed, the override value (possibly `""`) |
| not listed (and not covered by `all`) | **denied** |

Groups have the twin helper `routing.TokenVendorGroupPrefix(token, group) → (prefix, allowed)`:
allowed for a group in the token's `groups` (the group's prefix or the override) and, under
`all` + `include_groups`, for every group the principal owns (its own prefix); a group the
principal does not own is denied, and so is every group for a token with no user. Listing and
resolver ask the one helper, so the parity contract holds for groups as it does for accounts.

For an **own** account `all` wins over a listed entry (its override is not applied),
exactly as before sharing.

- **Listing.** `ownVendorAccountModels` (§6.7) skips a denied account and
  re-labels each remaining account's rows to `prefix + upstream_model`, so
  `/v1/models`, `/openai/v1/models`, `/anthropic/v1/models`, `/api/v1/models`,
  `/openai/api/v1/models` and every consumer of that one source advertise
  exactly the token's names.
- **Routing.** `resolveVendorAccount` (§4) skips a denied account and matches the
  request model against `prefix + upstream_model`. **The resolver reverse-maps the
  token's public name back to the raw vendor slug**: the target keeps the public
  name as the request model (usage rows record what the client asked for) and
  carries the row's `upstream_model` as its `ProviderModel`, which is what the
  vendor is sent. Matching the stored `gateway_model` instead would pin every token
  to the account's native prefix.

Sharing the helper is the parity contract: an advertised name cannot be
unroutable, and a routable name cannot be unadvertised. Reach and use are separate
questions asked in order: the grant (§4.6) decides which accounts the principal can
**reach**, this helper which of those the token **uses**. An override is purely a
**naming layer per token** — the stored catalog is the account's, written once by
discovery (§6) under its native prefix, and nothing is copied per token.

An empty override puts a vendor's own names into the token's namespace, so it can
share a name with a self-hosted model. The existing routing mode decides (§7): under
`vendor_first` the token's vendor account answers that name, under `fallback_only`
the self-hosted route does. That is the point of choosing bare names, but it is also
the reason to prefer a distinct prefix when both exist.

### 11.3 Name collisions

Two accounts can offer the same effective name: two accounts of one vendor with no
prefix, or an override that lands on another account's prefix. The two Google
accounts are a concrete case: a shim `google` account and a native `google_native`
account discover the same model names, so without a prefix on one of them they
collide (give one a distinct `model_prefix`, §6.5). Two layers handle it:

- **Rejected at save** (every entry with `all: false`; under `all: true` only the
  entries naming a non-own account). Creating or updating a token checks the
  effective names across the checked accounts' **current** models and refuses a
  duplicate with `400 portal.token_vendor_access_conflict`; the owner resolves it by
  giving one account a distinct override. The same save also refuses an account id the
  token's principal **cannot reach** (unknown, or someone else's and not shared with it:
  the same answer, so nothing leaks), a repeated one and a malformed enabled override
  value with `400 portal.token_vendor_access_invalid`. A transient failure to read the
  principal's own accounts is a `500`, and a failure to read one account's models is
  logged and skipped rather than failing the save (the backstop below still applies). An
  `all: true` policy that names no non-own account has no save-time check, because it
  names nothing to check.
- **A deterministic backstop at routing.** A collision that only emerges later —
  the vendor ships a model after the save, or an account's own prefix is changed —
  cannot be caught at save. The resolver enumerates accounts in the grant's **stable
  order** (the principal's own accounts first, then the shared ones, each in
  account-id order) and the **first** match wins, so an own account beats a shared one
  of the same name, the same rule that already applies to colliding native
  prefixes, while the model listings show a name once. Routing is therefore
  never ambiguous; the cost is that a shadowed account's model is unreachable under
  that name until the owner separates the prefixes.

**Groups and collisions.** Names are claimed **per opted-in source**. A group claims
`group prefix + model` for the **union** of its usable members' models (so members that expose
identical vendor ids do not collide with each other: the token opts into the group, not the
members); an account claims its own names. A name shared by a group and **one of its own members**
is not a conflict, because the group shadows the member (§12.2); membership decides, so a listed
member that cannot serve right now (`needs_reconnect`, disabled, a subscription while subscriptions
are off) is shadowed too. Any other shared effective name
(another group, or an account outside the group) is the same `400
portal.token_vendor_access_conflict`. The group save itself refuses a prefix that makes the
group's names collide with the owner's own accounts outside the group or with another own group
(`vendor_account_group.prefix_conflict`, all statuses counted), so the common `all` + `include_groups`
token cannot trip the token check by accident. The routing backstop order is own groups (id order),
then own accounts, then shared accounts.

### 11.4 Who is restricted: API tokens and the owner's chat-session policy

The opt-in binds **API tokens**, and the owner's interactive session carries one policy of the same shape:

| Principal | Vendor access |
|---|---|
| **API token** (user-owned) | Its stored policy; strict default none. Its own accounts are covered by `all`, a shared account only by a named entry. |
| **The owner's interactive portal session** (`sessionPrincipal`, with the trusted loopback chat acting for it) | The owner's **stored chat-session policy** (`users.chat_vendor_provider_access`, migration 115, [ADR-114](../09-architecture-decisions.md#adr-114--the-token-less-chat-session-carries-a-stored-per-user-vendor-policy-and-the-models-listing-can-be-read-as-a-run-as-token)), the same JSON shape and codec as a token's. The stored `''` means *unset* and resolves to `VendorAccess{All: true, IncludeGroups: true}`: all of the owner's own active accounts under their native prefixes and all of the owner's own groups, which is what every user had before the column existed. A non-empty value is the explicit policy, verbatim; an explicit "no providers" save is stored as `{"all":false}`, never as `''`, so it never collapses into *unset*. Because `all` never covers a shared account, a shared account is reachable from the token-less chat only when the policy **names** it (or a group containing it). The same policy applies to every call the session principal makes: the chat, the session's model listings, the Models page, the dashboard's live routes (§6.7) and session-cookie inference. The decode is tolerant, so a stored entry naming a deleted account or group matches nothing and never breaks the principal. The owner edits it on the chat-session card of the token list; the save is session-only ([API Surface](../reference/api-surface.md)). |
| **A run-as token** (a chat run, or a session call to `GET /api/portal/models`, that acts through one of the user's tokens) | That token's own stored policy, like any API call with it. It **replaces** the session policy entirely; the two are never merged. |
| **Service token** (a service id, no user id) | Its stored policy, writable on create and update (§11.6). A service owns no account, so `all: true` covers nothing for it; it reaches a shared account only when its policy **names** it **and** the service is **provisioned directly** into a resource group that contains it. A service token with no policy has no vendor access, as before. |

So by default a user sees and can chat with every account they own, and can narrow the
token-less chat (even to nothing) like any token, while a key they hand to a script
reaches only what they ticked for it, and no principal borrows an account without a named
choice. The token list's synthetic "chat session" row carries the **effective** policy as
`vendor_access` whenever the user row was read (unset reads back as
`{all: true, include_groups: true}`, an explicit zero as `{all: false}` with no accounts);
it is omitted only when that lookup fails, and the chat card then disables the editor and
sends no policy. A narrowed chat policy also narrows the token editor's override and
fallback model-target pickers, which are fed the session listing; this is an accepted
consequence (a follow-up may feed the editor an unrestricted own listing). Admins see each user's chat policy through
`GET /api/admin/users/{id}/tokens`, as they already see token policies; the admin PATCH
surface cannot write it.

### 11.5 Upgrade behavior

The strict default is a **deliberate behavior change** for any token that was
already calling a vendor model: after migration 85 its requests for those names fall
through to the self-hosted path and, finding no such model, end as
`routing.no_model_route`, and the model listings no longer advertise them, until the
owner opens the token and opts it in. The trade is accepted over the alternative of
defaulting existing tokens to `all: true`, which would leave every previously issued
key with access to accounts it was never meant for
([ADR-050](../09-architecture-decisions.md#adr-050--vendor-account-access-is-a-per-token-opt-in-enforced-in-listing-and-routing-through-one-prefix-helper),
[Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).
The feature is behind the default-off master flag (§7), so only a deployment that
enabled vendor accounts is affected.

### 11.6 Service tokens and the save-time check

A service token carries the same opt-in as a user token, on **new plumbing**:

- `vendor_access` is a field of `CreateServiceTokenRequest`,
  `UpdateServiceTokenRequest` and `ServiceTokenDTO`; `CreateServiceToken` writes the
  token's `VendorProviderAccess` column, `UpdateServiceToken`
  (`PATCH /api/portal/services/{id}/tokens/{tid}`, issue #421) replaces it wholesale
  when the field is present (absent keeps it, an empty policy resets to the strict
  default), and `RotateServiceToken` **preserves** it (it writes only the secret
  columns). The bearer
  lookup builds the policy onto the request principal for a service token exactly as for
  a user token.
- A service reaches a shared account only through a **direct service provision**
  (`ProvisionKindService`) into a containing resource group, the way a service reaches
  servers, because a service is in no management or user group, so there is no group
  path. The service-side resource-group self-service (`GET`/`PUT`/`DELETE
  /api/portal/services/{id}/resource-groups[/{rgId}]`, writing the same
  `resource_group_provisions` rows the group's provisions editor writes, for a caller who
  manages the service **and** is a member of an admin group the group is linked to) is the
  place a service manager sees and edits that provisioning.
- The save-time check validates against the **token's own principal**: the owning user
  for a user token (`userTokenPrincipal`), the service for a service token
  (`serviceTokenPrincipal`), **never the admin or delegate saving it**, because a token
  does not inherit its creator's reach.
- The check is **advisory; routing is the sole security gate.** Naming an account the
  principal cannot reach is harmless (routing re-evaluates the grant on every request and
  denies it, and a stale id matches nothing), so the check only keeps unreachable ids out
  of a new policy the way an unknown own id always was. The shared arm of the grant fails
  **closed** on a store error, which reads as "not reachable", the same answer routing
  gives in that window.

## 12. Vendor account groups

A **vendor account group** ("Anbieter-Gruppe") lets a user keep working when one account is used up.
It is a personal, ordered list of accounts of the **same vendor**: the gateway serves each request from
the first member that still has room and moves on when a member is almost used up or the vendor
answers a limit error. The typical group is "my Claude subscription first, a subscription shared
with me second, a paid Anthropic API key as the reserve". Decisions and rejected options:
[ADR-112](../09-architecture-decisions.md#adr-112--vendor-account-groups-are-personal-ordered-same-vendor-sets-that-shadow-their-members-fail-over-per-account-and-model-on-status-only-limit-errors-and-skip-thresholds-for-members-whose-usage-is-not-shared).

What a group is **not**: it cannot be shared with other users or services; it cannot span vendors (model
ids differ across vendors, so a failover by model name could not work); it does not balance load (the order
is a strict priority); it does not use per-model weekly windows (Anthropic's Opus and Sonnet weeklies) as
thresholds, those are caught by the limit-error failover (§12.4); and it is unrelated to the admin-managed
self-hosted **model groups** ([Routing & Model Selection](routing-and-model-selection.md)).

### 12.1 The entity

| Field | Meaning |
|---|---|
| `id` | `vag_` plus 32 hex characters (`compactRandomHex(16)`). |
| `owner_user_id` | The owning user, `on delete cascade`. Groups are personal; a service owns none. |
| `vendor` | The vendor id every member shares (`anthropic`, `openai`, `openrouter`, ...), fixed at create. "Same vendor" is equality of `vendor_accounts.vendor`, so the shim `google` and `google_native` cannot be mixed. |
| `name` | The user-facing label (trimmed, required). |
| `model_prefix` | The group's own namespace, with the account-prefix syntax (§1). May be empty. |
| `status` | `active` or `disabled`; a disabled group is neither listed nor routed. |
| `threshold_five_hour_pct`, `threshold_weekly_pct`, `threshold_credits_pct` | Whole percentages 1..100, default **99** (`routing.DefaultVendorGroupThresholdPct`). The credits threshold applies to the categories that report a percentage (Codex Business spend control, the OpenRouter and Kilo limit). |

The members are a separate link table with `(group_id, account_id, position)`: position is the priority
(lower first), an account may sit in several groups, and a delete of the group or of a member account
cascades the link row away. Routing and the portal view rely on the member **order**, never on positions being
contiguous (the memory store renumbers after an account delete, the SQL cascade leaves gaps), and the DTO's
`position` is the 1-based index in the returned order. Schema and migration 114:
[Data Model](../reference/data-model.md#external-vendor-accounts-anbieter).

**Adding a member** requires the group's vendor, a listed-once account, and that the account is **reachable by
the group owner at save time** (owned, or in the owner's routing grant, §4.6). That is a save-time check only:
routing re-checks reach on every request, so a later loss of access (the owner lowered the share level, removed
the provisioning, a subscription was switched off) needs no data step. The member row stays and is skipped, and
the management view marks it `not_usable` with reason `not_reachable`.

### 12.2 Selection

A request whose model starts with a group's effective prefix (§11.2) walks the group's members **in order** and
takes the first member that is **eligible**, with the upstream model being the request model minus that prefix:

1. **Reachable now** by the token's principal (the grant answer of `routableVendorAccounts`), of the group's
   vendor and not in the request's exclusion list (§12.4);
2. account `status = active` and, for a subscription account, `vendor_subscriptions_enabled` on (the resolver's
   `vendorAccountUsable`, the same gate the single-account loop applies);
3. it serves the requested `(upstream_model, dialect)` (the member's `vendor_account_models` rows, the same
   target builder as the account path);
4. **not over a threshold.** For each category the member reports (a percent that is known, `>= 0`), the member is
   over when `pct >= threshold` **and** that category's reset time is unknown or in the future. A category whose
   reset time has **passed** counts as renewed: the stale snapshot is not trusted past its own reset, so a
   five-hour window at 99.5 % with a reset in the past does not block position 1. An unknown category is unknown,
   never `0` and never over. Thresholds apply only when `ThresholdsApply` holds for the member: **the member
   belongs to the group's owner, or its owner has `share_usage_with_members` on** (§1.3). A shared member whose owner
   has not switched it on is **never** held against a threshold, because the borrower is not entitled to that
   account's figures and a skip at 99 % would reveal them; it is used until the vendor answers a limit error and
   §12.4 moves the request on;
5. **not in limit cooldown** for the requested upstream model (§12.4).

`routing.SelectVendorGroupMember` implements 4 and 5 over candidates built by the resolver; `VendorGroupMemberBlocks`
returns the reasons a member is blocked (`five_hour`, `weekly`, `credits`, `cooldown`, each with a percent and a
"free at" time or unknown), which the portal view reuses.

**All members blocked.** When no member is eligible but at least one passes rules 1 to 3, the request goes to the
member that becomes available **soonest**: a member's free-at time is the **latest** end among the categories that
block it (and its cooldown), a member with no known end sorts last, ties keep position order. The vendor's own
answer, success or limit error, is then relayed under the **existing** header rules (the entitlement and the
`send_usage_limits` token switch are unchanged), so Claude Code shows the vendor's limit message where it is
entitled to it. This fallback is **off** on a failover pass (a non-empty exclusion list): a member the request
already tried is never retried, and a blocked one is not substituted.

**No usable member.** If no member passes rules 1 to 3 (every share revoked, account disabled, subscription
switched off or model missing), the group does **not serve** the name and resolution continues as if the group were
unknown: the next group, then the own and shared accounts and the standard path, never a `500`.

**A usage pull is requested** for every usable member blocked by a threshold whose reset time is unknown, through
the `routing.VendorUsagePuller` seam (§12.5); the call is a cheap in-memory check and never blocks the resolve.

**Precedence and shadowing.** Groups take part in the vendor branch and in `vendor_account_routing_mode`
(`vendor_first` / `fallback_only`, §7) exactly like accounts. The group step runs **before** the single-account
loop, so **a group shadows its own members**: when a token uses a group and one of its member accounts under the
same effective name (the typical case: an own Claude subscription with an empty prefix, a group with an empty prefix
that starts with it, a token with "all + incl. groups"), the group answers that name. This is safe because the group
serves that member first anyway, and it is what makes plain names such as `claude-opus-4-5` fail over without extra
setup. Every other collision is refused at save (§11.3); the routing backstop order is own groups (id order), then
own accounts, then shared accounts.

### 12.3 Reach, policy and listing

- **A group never widens reach.** The resolver builds its candidates only from the grant's answer (§4.6), so a
  member the principal could not reach anyway does not exist for the group. Losing access to a shared account
  silently removes it.
- **A token opted into a group uses its members through the group** even when a shared member is not named under
  `accounts`. This is the deliberate exception to "a shared account is used only when an entry names it" (§11.1,
  ADR-050): putting a shared account into a group is the user's own named choice, and the grant still applies. The
  portal session carries the stored chat-session policy (§11.4; unset is `all` + `include_groups`), so by default it
  reaches a shared account only through a group, and through a named entry when the owner added one.
- **A deleted group or member still named in a token policy matches nothing** (a group id not found, a member not in
  the grant) and never breaks token decode, listing or routing.
- **Listing** is §6.7: the union of the usable members' models under the group prefix, thresholds ignored.
- **Principals.** The group step runs only for a principal with a user id (a service owns no group) and reads the
  owner's groups on a vendor-eligible request **only when the token can use a group** at all (`all` + `include_groups`,
  or a listed group: `routing.TokenUsesVendorGroups`); the listing's group half applies the same gate, so a token that
  uses no group never reads the group tables and a failing group read cannot fail its resolve or listing.

### 12.4 Failover on vendor limit errors

When the member the group chose answers with a **limit error** before the client has received any upstream byte, the
gateway moves the request to the next eligible member, and the client never sees the refusal. The mechanism
(`vendor_group_failover.go`):

1. **Limit errors are decided by status alone: HTTP 429 and HTTP 402** (`provider.IsLimitStatus`). OpenAI
   `insufficient_quota` and Codex `usage_limit_reached` arrive as 429, so no body is parsed. 5xx and 529
   (`overloaded`) are **not** limit errors: a vendor outage must not silently move traffic to a paid reserve.
2. The refusal's headers are **scraped** into the member's usage snapshot, as for any served response.
3. The member is put into a **cooldown for the requested upstream model**, in the in-memory
   `routing.VendorLimitCooldowns` registry keyed by `(account id, upstream model)`, not by account: a per-model weekly
   window (Opus) can be days away, and an account-wide block would push the other models to the paid reserve while
   the subscription still has room. Account-wide exhaustion is what the thresholds of §12.2 cover. The cooldown ends
   at the **earliest** of `Retry-After`, the scraped Anthropic unified reset and the reset of every Codex window
   reported at 100 % or more, each **only when it lies after now** (a reset already in the past would create a
   zero-length cooldown and is ignored); with none known it is `routing.DefaultVendorLimitCooldown`, **60 s**. Each
   entry also keeps a second, **public end** built from `Retry-After` or the 60 s default **alone**, never from a scraped
   reset (`vendorLimitPublicCooldownUntil`): routing honours the precise end (`Until`, `Active`), and the group view
   shows the public one (`ActivePublic`) for a member whose usage the group owner is not entitled to see (§12.7), so a
   cooldown end cannot reveal that account's window reset. The registry is process-wide per `(account, model)`, so
   this holds whoever's request set the cooldown. Each end expires on its own and the entry goes once both have. The
   registry is process-local and unpersisted, it only bridges the time until the next scrape or pull tells the truth,
   and a restart forgets it.
4. The request is **resolved again with that member excluded** (`Request.ExcludeVendorAccountIDs`, mirroring
   `ExcludeInstanceKeys`), in two steps. First a **probe** (`Request.ProbeVendorAccounts`, `probeOtherGroupMember`):
   the resolver answers from the vendor branch alone and never runs the self-hosted path, so the probe never waits in
   an admission queue, writes, refreshes or deletes an affinity pin, reserves a session slot or signals demand; with
   no vendor target it answers `ErrNoModelRoute`. Only when the probe found another member does the resolve step of
   the path in hand run for real, and the request runs on its target as a fresh attempt. Both answers are taken
   **only** when they are a target of the **same group** that is not excluded (`isOtherGroupMember`): the resolver's
   own-account step ignores the exclusion list, so where a group prefix shadows an own account's, a re-resolve could
   return the very account that refused, outside the group; that, an error, or no target ends the failover and the
   original answer is relayed. Without the probe, a group that had run out of members in `vendor_first` mode fell
   through to a self-hosted mapping of the same model name: the re-resolve then waited in that mapping's admission
   queue and pinned the token to a target it discarded. The probe does not consult the routing mode; in
   `fallback_only` the real resolve of an accepted probe runs the mode's order again and is checked the same way, so
   it can still park only when a self-hosted route appeared in between. The one effect a probe shares with a real
   resolve is the group step's usage pull (§12.5), a throttled, non-blocking refresh of the members' snapshots.
5. A limit answer on the new member fails over again with the exclusion list grown, so **each member is tried at most
   once** per request. With none left the client gets the **last** vendor answer: verbatim on the passthrough, and the
   translate path's `502 provider.unavailable` (changing that mapping is out of scope).

Only the attempt that answers writes the request's usage row (one row per request, with `account_id` the serving
member and `vendor_group_id` the group, §12.6). A target that did not come from a group never fails over, and a single
account behaves exactly as it always has. The request body must be replayable (it is buffered before dispatch).

**The gateway's own vendor cost limits** (§5.7) move a request inside the group the same way, but before the upstream
call: a member whose per-user or total cap is past its tolerance band is excluded and the request re-resolved, and only
a non-excluded member of the same group is accepted. Each failover re-resolve runs that check too, so a member that is
over its cost limit is never the next member; a cost refusal there ends the failover, and the client gets the vendor's
own limit answer as above. That re-resolve probes first as well, so a group out of members is refused at once with
the cost limit's `429`, never with a self-hosted mapping's `503` admission timeout, and leaves nothing behind.

**Where it hooks in.**

- *Passthrough* (Claude Code `/v1/messages`, Codex `/v1/responses`): in `proxyNative`, where the upstream status is
  already peeked before anything is written (the place where a lost instance is re-selected). A limit status on a group
  target calls `vendorGroupFailover` with `resolveTarget` and relays the next member. The refused attempt's active
  row, connection and watchdog are released (the `release` callback of `nativeRelay.vendorFailover`) before the next
  member's stream is relayed.
- *Translate* (`/v1/chat/completions` and the translate modes): the provider clients classify 429 and 402 into a typed
  `provider.LimitError` (status, parsed `Retry-After`, a clone of the headers for the scrape; it unwraps to
  `ErrUnavailable`, so every other consumer keeps its behavior). The buffered path (`completeOn`) and the stream path
  (`streamSession.vendorFailover`) fail over using `resolveTranslateTarget`.
- **"Before any response byte" means before any upstream byte.** A streamed translate response may already have sent
  the gateway's own opening frames (`response.created` / `response.in_progress`, `message_start`); those are
  member-independent, so a failover is still allowed after them, and the first upstream event ends the window
  (`delivered`). The cost is one stream whose content came from the second member under the first member's opening
  frames, which corrupts nothing. After the first upstream event the client keeps the stream it has, even on a limit.

### 12.5 Usage data and the group pull

The passive Anthropic scrape already reads both windows with their own reset times (§5.1). A group additionally needs
a member's reset time without waiting for a served request, so an **Anthropic subscription** has an active pull since
this feature (§5.2, `FetchAnthropicSubscriptionUsage`): `GET https://api.anthropic.com/api/oauth/usage` with the
subscription's OAuth bearer, `anthropic-beta: oauth-2025-04-20` and the Claude CLI-shaped
`User-Agent: claude-cli/2.1.0 (external, cli)`, returning `five_hour` and `seven_day` with `utilization` (0..100) and
`resets_at`, `five_hour` being `null` on a weekly-only plan. The endpoint and the user agent are **VERIFY-LIVE**
(`AnthropicOAuthUsageURL`, `AnthropicUsageUserAgent`): community-documented, never confirmed against a real account by
this project, and ToS-restricted like the whole subscription path (§10). It is written through the merge rule (§5.3).

**When pulls run**, for any account with an active pull: on the existing triggers (usage view open or refresh, models
refresh, connect), and, for a **group member skipped by a threshold whose reset time is unknown**, on request of the
resolver through `routing.VendorUsagePuller.RequestVendorUsagePull` (implemented by `portal.Service`):

- **at most once per 15 minutes per account** (`vendorGroupUsagePullInterval`), enforced by an in-memory throttle;
- **asynchronously**: the call only consults the throttle and starts a detached goroutine with its own bounded
  context, so the vendor is never asked on the request path and the resolver is never blocked;
- with **exponential backoff after a 429** from the usage endpoint (`ErrUsageRateLimited`): the wait doubles per
  consecutive 429 and is **capped at 4 hours** (`vendorGroupUsagePullMaxBackoff`); a good fetch resets it;
- fail-soft: whether the account has an active pull at all is decided in the goroutine (an account without one costs a
  throttled goroutine at most), an expired token is renewed through the gateway's locked refresher, and every miss
  leaves the stored snapshot as it was.

The throttle is per process and forgotten at restart, which at worst repeats one pull. The manual and lazy refreshes of
§5.5 do not consult the group backoff (they are user actions).

### 12.6 Attribution and client-facing limits

- **Usage events.** `account_id` stays the member that actually served; `vendor_group_id` records the group (empty
  when the request was not routed through one; the usage list JSON carries it `omitempty`). Analytics may filter by
  group later; this only records it.
- **Window caches.** The per-principal caches of the Claude Code and Codex limit displays (§4.1, ADR-106, ADR-108) attach
  the principal's last cached subscription windows to a response that carries none. For a response served by a **group
  member that reports no windows** (an API-key reserve), nothing is attached and the principal's cached entry is
  **dropped** (`Drop(key)`, whatever account it was observed from), so the client never shows, and never blocks itself
  on, the windows of a member the group skipped. A member that reports windows overwrites the entry as before. There is
  no aggregation across members, and nothing is written for a token without `send_usage_limits` (ADR-110). The drop runs
  on the attach path, so a path that skips attach (a Codex takeover, the `send_usage_limits` gate) can leave a skipped
  member's entry until the next observation.

### 12.7 Management and dashboard

- **Portal.** Groups are managed on the **"Anbieter" / "Providers"** page next to the accounts
  (`VendorAccountGroupsSection.tsx`): create, rename, enable or disable, delete; set the prefix (the vendor is fixed after
  create); three threshold fields with a hint that each applies only where the account reports that category; a member
  list with reorder, add from the usable accounts of the same vendor
  ([§4.7](#47-usage-selection-lists), shared ones labelled with their owner) and remove.
  Existing members remain visible with their status and can be removed after they lose reach;
  they are not offered as new candidates. The token editor lists groups with the account checkbox pattern and the nested "incl. groups" checkbox
  (`TokenList.tsx`, §11.1).
- **Member states.** `GET /api/portal/vendor-account-groups[/{id}]`
  ([API surface](../reference/api-surface.md#vendor-account-groups)) renders each member as `active` (the one routing
  picks), `available`, `over_threshold` (reason: the first blocking category, with percent and the moment every block
  lifts), `cooldown` (the models and the end) or `not_usable` (`disabled`, `needs_reconnect`, `subscriptions_disabled`,
  `not_reachable`). `active_member_id` is the member routing would pick **ignoring the requested model**, so it is
  model-independent. For a shared member without the owner's usage opt-in the line never carries percent, usage or a
  window reset: only active, cooldown (the cooldown's public end from `Retry-After` or the 60 s default, never a scraped
  reset, §12.4; both `cooldowns[].until` and `free_at`) or not usable. Past that public end the view shows the member
  without a cooldown even while routing still skips it until the precise end.
- **Dashboard.** `DashboardVendorGroups.tsx` sits next to the vendor usage cards (§5.4), polls the same group endpoint and
  shows per group its name, the active member and one compact line per member, labelling a skipped member from the DTO's
  `reason` (never by guessing from the percent). It is behind the same `vendor_accounts_enabled` gate as the vendor usage
  section.

### 12.8 Switches and errors

Everything sits behind `vendor_accounts_enabled` (§7); there is no new feature flag, no new system setting and no
ServerAgent change. The group endpoints answer `409 vendor_accounts.module_disabled` while the flag is off. The stable
`vendor_account_group.*` error codes are `not_found` (404), `forbidden` (403), `name_required`, `vendor_invalid`,
`model_prefix_invalid`, `status_invalid`, `threshold_invalid`, `member_vendor_mismatch`, `member_unreachable`,
`member_duplicate` and `prefix_conflict` (all 400) and `failed` (500); the token policy reuses
`portal.token_vendor_access_invalid` and `portal.token_vendor_access_conflict` (§11.3). The table is in the
[API surface](../reference/api-surface.md#vendor-account-groups).

## Related chapters

- [Routing & Model Selection](routing-and-model-selection.md) — the resolver and
  candidate scoring the vendor-account source plugs into.
- [API Compatibility & Inference](compatibility-and-inference.md) — endpoint
  modes, native passthrough vs. translate, the neutral inference model.
- [Security, Authentication & Authorization](security-auth-rbac.md) — scopes and
  object-level authorization.
- [Data Model](../reference/data-model.md#external-vendor-accounts-anbieter) — the
  three tables and the `usage_events.account_id` column (migration 82), the
  prefix and display-name columns (migration 83), the usage snapshot's
  spend-control columns (migration 84), the per-token
  `api_tokens.vendor_provider_access` column (migration 85), the
  preset accounts' (OpenAI-compatible and native Gemini) `vendor_accounts.base_url`
  column (migration 86) and the share model (migrations 90 to 92: the
  `can_manage_vendor_accounts` flag, `share_level` / `system_group_id`,
  `vendor_account_admin_groups` and `resource_group_vendor_accounts`) and the vendor account groups
  (migration 114: `vendor_account_groups`, `vendor_account_group_members`, `usage_events.vendor_group_id`).
- [HTTP API Surface](../reference/api-surface.md#vendor-accounts-anbieter) — the
  `/api/portal/vendor-accounts*` routes (the model and usage refreshes and the
  share-level, management-group and resource-group endpoints included) and
  their error codes; [token vendor access](../reference/api-surface.md#token-vendor-access)
  for the per-token `vendor_access` field and its two error codes.
- [Security, Authentication & Authorization §12](security-auth-rbac.md#12-delegated--resource-scoped-authorization)
  — the vendor-account row of the delegated-authorization table and the
  `can_manage_vendor_accounts` co-manager permission.
- [Configuration & Environment Variables](../reference/config-env.md) — the cipher
  key and the six system settings.
- [ADR-049](../09-architecture-decisions.md#adr-049--vendor-accounts-are-a-first-class-entity-the-subscription-oauth-path-is-experimental-and-tos-restricted)
  — the first-class-entity and experimental-subscription decisions.
- [ADR-050](../09-architecture-decisions.md#adr-050--vendor-account-access-is-a-per-token-opt-in-enforced-in-listing-and-routing-through-one-prefix-helper)
  — the per-token opt-in, the shared prefix helper and the collision policy.
- [ADR-051](../09-architecture-decisions.md#adr-051--anthropic-translate-prompt-caching-is-flag-gated-decided-at-the-gateway-by-a-hybrid-auto-switch-and-placed-by-the-provider)
  — translate prompt caching: the flag, the hybrid auto-switch and where the
  breakpoints go.
- [ADR-052](../09-architecture-decisions.md#adr-052--openai-compatible-vendors-are-presets-over-one-openai-client-a-stored-root-url-plus-a-registry-derived-path-prefix)
  — OpenAI-compatible vendors as presets over one OpenAI client: the registry, the
  stored root, the path prefix and the owner-supplied base-URL trust model.
- [ADR-053](../09-architecture-decisions.md#adr-053--usagecredits-for-api-key-vendor-accounts-a-per-preset-usage-strategy-over-the-existing-oauth-only-pull-path)
  — usage/credits for api-key vendor accounts: the per-preset usage strategy, its
  root-relative path and the single-writer store of the api-key pull.
- [ADR-054](../09-architecture-decisions.md#adr-054--native-google-gemini-dialect-its-own-vendor-id-and-provider-kind-selected-by-the-preset-dialect-field-over-a-leaf-translation-package)
  — the native Gemini dialect: its own vendor id and provider kind, the preset
  `Dialect` selector, the shared `geminiwire` translation package and the
  translate-only scope.
- [ADR-060](../09-architecture-decisions.md#adr-060--shared-vendor-accounts-a-tiered-share-level-a-pure-routing-grant-authorization-by-level-and-a-per-account-opt-in)
  — shared vendor accounts: the tiered share level, management that mirrors servers
  with a routing grant that does not, authorization by level, the subscription cap and
  the per-account opt-in across user and service tokens.
- [ADR-112](../09-architecture-decisions.md#adr-112--vendor-account-groups-are-personal-ordered-same-vendor-sets-that-shadow-their-members-fail-over-per-account-and-model-on-status-only-limit-errors-and-skip-thresholds-for-members-whose-usage-is-not-shared)
  — vendor account groups: personal ordered same-vendor sets, shadowing, status-only limit failover with a per-model
  cooldown, thresholds skipped for members whose usage is not shared, and the share-usage default on for new accounts.

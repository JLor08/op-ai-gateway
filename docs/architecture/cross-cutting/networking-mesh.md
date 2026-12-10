# Networking & Mesh (NetBird)

How the gateway integrates with [NetBird](https://netbird.io) as an optional
WireGuard-based overlay mesh, manages its own admin-API credential, keeps
fleet peers/groups/policies in sync, can restrict itself to mesh-only
transport, and how the agent↔gateway WebSocket rides on top of it.

NetBird is entirely optional: every mechanism in this chapter is a no-op when
the module is off (no URL/token configured), and every reconcile pass fails
open rather than tearing down a working deployment on a transient NetBird
outage.

## 1. Overview

```mermaid
flowchart TB
    subgraph internet["Public internet"]
        client["AI client / browser"]
    end

    subgraph host["Gateway host (docker-compose)"]
        nginx["nginx edge<br/>:80 / :443"]
        subgraph netns["shared network namespace"]
            sidecar["NetBird sidecar<br/>(netbird-enroll-entrypoint.sh)"]
            backend["gateway backend<br/>op-ai-gateway<br/>(binds wt0 100.x.x.x)"]
        end
    end

    subgraph mesh["NetBird overlay (self-hosted or cloud)"]
        mgmt["Management API<br/>/api/groups /api/peers<br/>/api/policies /api/setup-keys"]
    end

    subgraph server["AI server host"]
        agentpeer["NetBird peer<br/>(wt0)"]
        agent["server-agent<br/>op-ai-server-agent"]
        app["Ollama / llama.cpp / vLLM"]
    end

    client -->|"HTTPS"| nginx
    nginx -->|"http://netbird:8080"| backend
    backend -.->|"admin PAT (Token header)"| mgmt
    backend <-->|"WireGuard tunnel"| agentpeer
    sidecar <-->|"WireGuard tunnel"| mgmt
    agent -->|"Bearer agent token<br/>HTTP(S) + WSS<br/>via wt0"| backend
    agent -->|"localhost"| app
```

- **Gateway side** (`internal/netbird`, `internal/gateway`, `cmd/gateway`): a
  minimal admin-API client, the per-server linkage/settings, two background
  reconcile loops, and a second `http.Server` bound to the gateway's own mesh
  IP.
- **AI-server side** (`server-agent`): each server runs its own NetBird peer
  (managed by the operator or auto-enrolled) plus a `server-agent` process
  that authenticates to the gateway with a bearer *agent token* over the mesh.
- **Everything is additive.** With NetBird off, servers are reached by their
  configured domain/IP exactly as before; NetBird only adds an overlay
  identity, optional access policies, and an optional isolation boundary.

## 2. The NetBird admin-API client

`internal/netbird/netbird.go` is a small, dependency-free (`net/http` +
stdlib only) client for the NetBird management API. It is used exclusively by
the gateway's reconcile logic — never imported by anything that could leak
the token.

- **Auth.** `Authorization: Token <token>` (NetBird's own scheme, not
  `Bearer`). The token never appears in a log line or error message
  (`tolerantMessage` clips and sanitizes response bodies; every error string
  is built from the method/path/status only).
- **Timeouts.** Every call gets an explicit `context.WithTimeout` via a
  per-call `*http.Client` — `netbird.Config` is never used with
  `http.DefaultClient`, which has none.
- **Errors.** `ErrAuth` is returned uniformly for 401/403 and is
  `errors.Is`-checkable; delete operations (`DeleteGroup`, `DeletePeer`,
  `DeleteSetupKey`, `DeleteToken`) treat a 404 as success (idempotent).
- **Surface:** setup keys, groups (`ListGroups`/`CreateGroup`/`GetGroup`/
  `UpdateGroupPeers`/`DeleteGroup`), peers (`ListPeers`/`GetPeer`/
  `UpdatePeerName`/`DeletePeer`), access-control policies (`ListPolicies`/
  `CreatePolicy`/`UpdatePolicy`/`DeletePolicy`), the account (`GetAccount`/
  `UpdateAccountSettings` — read-modify-write over a raw `map[string]any` so
  unmanaged settings keys are preserved), and personal access tokens
  (`ListUsers`/`ResolveCurrentUserID`/`ListTokens`/`CreateToken`/
  `DeleteToken`).
- `CanonicalGroupsJSON` sorts and marshals a peer's policy-group refs into the
  exact byte form the gateway stores in `ai_servers.netbird_group_ids`, so the
  sync mirror and the interactive editor never oscillate against each other.

## 3. The admin PAT token lifecycle

The gateway's own NetBird credential is a personal access token (PAT) it
manages end-to-end (`internal/portal/service_netbird_token.go`).

| Concern | Behavior |
|---|---|
| Naming | Every gateway-minted PAT is named `op-gateway`, valid 365 days. |
| Manual rotation | `POST /api/system/netbird/rotate-token` → `Service.RotateNetbirdToken`. |
| Auto-rotation | `MaybeRotateNetbirdToken`, called every reconcile-B tick. Rotates only a *gateway-managed* token (known id + expiry) within `netbird_token_rotate_before_days` (`OP_AI_GATEWAY_NETBIRD_TOKEN_ROTATE_BEFORE_DAYS`, default 14; `0` disables). |
| Cooldown | A package constant `netbirdTokenRotateCooldown` = 1 hour prevents a persistently failing auto-rotation from hammering NetBird every tick. |
| Sequence | Create a new PAT → **verify it** with a `Ping` using the new token → seal + persist (`netbird_token_id`, `_expires_at`, then the sealed token, in that order) → best-effort delete the old PAT. |
| Rollback | Any failure before the credential is switched deletes the orphan new token and leaves the old one active untouched — a rotation can never brick the module. |
| Never logged | The plaintext token is returned only once (create), never logged, and the read-only status endpoint (`NetbirdTokenStatus` / `GET /api/system/netbird/token-status`) reports only `name`/`expiration_date`/`days_remaining`/`last_used`. |

Writing metadata (`netbird_token_id`/`_expires_at`) **before** the sealed
credential means the last write is always the credential itself: if any write
in the sequence fails, `netbird_token` still points at the old, working
token, and the only residual is stale metadata that self-heals on the next
rotation or resolve.

## 4. Peers, groups, and policies

`Service.SetServerNetbird` (`internal/portal/service_netbird_peers.go`) is the system-admin
linkage editor behind `PUT /api/system/servers/{id}/netbird` — it sets a
server's `NetbirdEnabled` flag, its linked `NetbirdPeerID`, its desired
policy `NetbirdGroupIDs`, and three more flags described in §5. Linking a
peer runs a synchronous best-effort reconcile (rename the peer to the server
name, adopt its DNS label as the server domain, ensure the per-server
tracking group `op-gw-<server-id>` exists and contains the peer, push the
desired policy-group delta). Any NetBird error there leaves the stored
linkage untouched — the background loops below converge it later — and never
clears an already-good domain.

**Two background loops** (`cmd/gateway/netbird_sync.go`), both driven by
`portal.NetbirdPolicySettings` (floored at 10s, reconcile interval ≥ peer
interval):

| Loop | Cadence (default) | Does |
|---|---|---|
| **A — peer sync** | `netbird_sync_interval_seconds` (60s, floor 30s) | Per server: resolve its enrolled peer (by stored id, else the first peer of its tracking group), apply the **one-peer backstop** (below), rename it to match the server, and write domain/peer-id/connected on a real change only. Fires `onOnline(serverID)` on a `false→true` connection transition. |
| **B — group + policy reconcile** | same setting, ≥ Loop A | Mirrors every enabled server's NetBird groups, then (if `manage_policies` is on) diffs/creates/updates one managed access policy `op-gw-access-<id>` per server plus four fleet-wide policies (§6/§7), all under one lock (`netbirdPolicyMu`) so two concurrent passes never double-create a policy. Also runs `MaybeRotateNetbirdToken` (§3) and, if configured, enforces deny-by-default (disables NetBird's built-in `Default` catch-all policy). |

**The access policy opens the storage port.** The managed policy `op-gw-access-<id>` of a
server lists the ports the gateway may reach: the proxied and plaintext ports of its
applications and, while the server's storage role is **effective** (the agent declared
`storage_role`, reported capabilities and has a storage directory), the `listen_port`
of its storage listener from the capabilities report. A capabilities report that changes
that port reconciles the policy in the background (the first report of a server in a
gateway process counts as a change);
while the agent's features are not known yet (right after a gateway restart) a configured
directory keeps the port open instead of closing it for a moment, and an agent that declares
its features without `storage_role` closes it on the next reconcile. A server with no
applications but an effective storage role still gets a policy. The listener itself
accepts plaintext only from mesh (`100.64.0.0/10`) or loopback peers and serves TLS to any peer
when it holds a leaf ([Storage Servers §9](storage-servers.md#9-the-storage-listener)).

A copy over the mesh needs a rule of its own, the `op-gw-storage-<id>` family
([§13](#13-storage-copy-policies-op-gw-storage)), and so does a storage mirror client, the
`op-gw-mirror-<id>` family ([§14](#14-storage-mirror-policies-op-gw-mirror)); the access policy
opens the listener for the gateway only.

The gateway manages four policy families, each under its own name prefix and never touching
another's: `op-gw-access-<server id>` (this section), `op-gw-rpc-<member server id>`
([§12](#12-rpc-cluster-policies-op-gw-rpc)), `op-gw-storage-<storage server id>`
([§13](#13-storage-copy-policies-op-gw-storage)) and `op-gw-mirror-<storage server id>`
([§14](#14-storage-mirror-policies-op-gw-mirror)).

A send on the loop's `trigger` channel (used after a NetBird `dns_domain`
change) forces an extra Loop-A pass immediately, independent of the ticker.

**The one-peer backstop** (`dedupTrackingGroup`) keeps a server's own
tracking group down to a single peer: when it holds more than one (a
re-enrollment leaving a stale duplicate), it fetches every member, picks the
winner (connected/most-recently-seen, ties broken by peer id), best-effort
deletes every loser, and adopts the winner. It is conservative — any partial
read (a `GetPeer` failure on any member) skips the dedup for that tick rather
than deleting on incomplete information.

**Gateway-peer autoselect.** The gateway's *own* mesh identity is resolved
the same way: `Service.ReconcileGatewayPeer` picks the live winner peer of
the `op-gw-portal` group (connected beats disconnected, then latest
`last_seen`) whenever the stored `netbird_gateway_peer_id` is empty or no
longer a group member, and renames it to `netbird_gateway_peer_name` when
configured. `startGatewayPeerReconcileLoop` (`cmd/gateway/agent_listener.go`) runs this
on the same `netbird_sync_interval_seconds` cadence (floored at 30s) and then
rebinds the agent listener(s) — see §8 — so a freshly-enrolled sidecar
becomes the live agent listener within one interval, with no restart.

## 5. Per-server NetBird settings

`routing.AIServer` carries seven NetBird columns (migrations 18–19, 20, 21,
24–25), plus the mesh IPv4 the peer sync records (`NetbirdIP`, migration 103,
the address a `mesh` RPC cluster dials, §12):

| Field | Meaning |
|---|---|
| `NetbirdEnabled` | Server participates in NetBird at all. |
| `NetbirdGroupID` / `NetbirdPeerID` | The server's tracking group and resolved peer (state, not operator input). |
| `NetbirdGroupIDs` | The portal's canonical mirror (§2) of the peer's *policy* groups. |
| `NetbirdPeerManaged` | This peer's setup key/tracking group originated from the gateway (governs whether a key can be regenerated). |
| `NetbirdPolicyOverride` | Per-server opt-in/opt-out of the managed access policy, independent of the account-wide scope. |
| `NetbirdAllowPing` | The gateway may ICMP-ping this server (feeds the fleet `op-gw-ping-servers` policy, §7). |
| `NetbirdPingExclude` | Opt this server *out* of ping when the account-wide "ping everything" switch is on — mutually exclusive with `NetbirdAllowPing`. |

## 6. NetBird-only ("mesh-only") transport

The runtime toggle `netbird_only` (`Service.NetbirdOnly`) turns three
independent enforcement points on at once, all fail-open on any error:

1. **Inbound isolation on the public listener.** `Server.routes()`
   (`internal/gateway/server.go`) gates several `/api/portal/agent-*` and
   `/api/agent/v1/*` routes behind `AgentListenerActive() &&
   Portal.NetbirdOnly(ctx)` — reachable on the public mux only while *no*
   mesh agent listener exists at all (the fail-safe: losing the agent
   listener never silently locks agents out).
2. **Source verification on the agent listener.** `agentSourceRefused`
   (`internal/gateway/agent_netbird_gate.go`) refuses an agent request whose
   connection's *local* address does not equal the gateway's own resolved
   mesh peer IP — catching a host-published bind (someone exposed the agent
   port outside the mesh) that a mesh-bound listener's local address would
   never trigger. The resolved IP is cached for 5s (500ms on a resolve
   *error*, so a blip self-heals fast without hammering NetBird on every
   telemetry/stream request).
3. **Outbound "force server in network" restriction.** `probeServer`
   (`cmd/gateway/app_health.go`) computes `offMesh := netbirdOnly &&
   !server.NetbirdEnabled`: an off-mesh server's applications are forced
   unreachable (`netbird_only: off-mesh server excluded`) *before* any probe
   runs, and its loaded-model/context-size probes are skipped entirely — so
   with the switch on, routing and the offered-models list only ever consider
   servers that are actually NetBird peers. A server that *is* NetBird-enabled
   is unaffected; its reachability still comes from the real probe over the
   tunnel.

`GET /api/portal/netbird/enabled` exposes the module/only-mode flags (never
the URL/token/group) so the portal shell can show/hide NetBird actions for
any authenticated user; `GET /api/system/netbird/status` gives the
system-admin panel the fuller picture (agent-listener address, selected
gateway peer + live connected state, policy-management counts, and whether a
sidecar-enrollment key file is wired).

## 7. ICMP ping health

`internal/ping.PingHost` sends an **unprivileged** ICMP echo
(`golang.org/x/net/icmp`, UDP-style socket — no `CAP_NET_RAW` required,
subject to the host's `ping_group_range` sysctl on Linux) and returns
`ErrICMPUnavailable` when the environment forbids it, never a hard failure.

- `POST /api/portal/servers/{id}/ping` runs one ping from the gateway to the
  server's domain (owner-or-admin, always `200 {ok, latency_ms}` or `{ok:
  false, error}` — never blocks the panel).
- The fleet-wide managed policies `op-gw-ping-gateway` (servers → gateway)
  and `op-gw-ping-servers` (gateway → every `NetbirdAllowPing` server, unless
  individually `NetbirdPingExclude`d unless the account-wide "ping everyone"
  switch is off) are reconciled by Loop B (§4) so the mesh ACLs actually
  *permit* the ICMP the panel and the health checks rely on — a NetBird
  overlay defaults to allowing only what an explicit policy names.

## 8. The gateway's own agent listener

The gateway can bind a **second** `http.Server` directly to its NetBird IP,
serving only `/api/agent/v1/*` and `/healthz` (`s.agentMux`,
`internal/gateway/server.go`). `startAgentListener` /
`startGatewayPeerReconcileLoop` (`cmd/gateway/agent_listener.go`)
own its lifecycle via an `agentListenerManager` that reconciles
live, on every gateway-peer-reconcile tick, toward the desired topology —
never tearing down a working listener on a transient resolve error.

**Address resolution** (`resolveAgentAddr` / `resolveAgentTLSAddr`):
an explicit `OP_AI_GATEWAY_AGENT_ADDR` (or `_TLS_ADDR`) always wins; otherwise
the bind host is the **selected gateway peer's live NetBird IP** +
`OP_AI_GATEWAY_AGENT_PORT` (default `8081`) / `_AGENT_TLS_PORT` (default
`8443`) — so the listener address tracks peer autoselect (§4) automatically.
No peer selected ⇒ no listener; a resolve *error* leaves the current listener
untouched (fail-safe).

**Two topologies**, switched at runtime by `cert_mesh_tls_mode`
(`combined`/`separate`, env-fallback `OP_AI_GATEWAY_AGENT_TLS_SEPARATE`):

| Mode | Behavior |
|---|---|
| `combined` (default) | **One** socket at the plain address. A `sniffListener` (`cmd/gateway/agent_tls_listener.go`) peeks the first byte of every accepted connection: `0x16` (a TLS handshake) upgrades it in place via `tls.Server` with a hot-swappable certificate holder; anything else is served as plain HTTP. No half-open state — a peek timeout or read failure simply drops that one connection. |
| `separate` | **Two** dedicated sockets: a plain-only bind at the `AGENT_ADDR`/`AGENT_PORT` address, and a TLS-only bind (`tls.NewListener`, never accepts plaintext) at the `AGENT_TLS_ADDR`/`AGENT_TLS_PORT` address — brought up only once mesh certificate material actually exists. |

Every rebind follows a **listen-before-stop** discipline: the new socket is
acquired first, and the old one is only torn down on success, so a
misconfigured or momentarily-unreachable peer IP never drops a working
listener. A same-address TLS *promotion* (material appearing after a plain
listener is already up) is the one unavoidable stop-first case, softened by a
bounded `relistenWithRetry`. A certificate-read failure keeps serving the
**last-good** leaf rather than downgrading to plaintext or dropping the
listener. See [Certificates & TLS](certificates-tls.md) for how that leaf is
issued and rotated.

## 9. The NetBird sidecar (compose deployment)

The reference `docker-compose.yml` runs NetBird as a dedicated `netbird`
service that the `backend` container joins via `network_mode:
"service:netbird"` — the gateway process sees the sidecar's `wt0` interface
and 100.x IP as its own, which is what lets it bind the agent listener there.

> **Single point of failure, by construction.** Because `backend` shares the
> sidecar's network namespace, a crashing `netbird up` (inside the `netbird`
> container) takes the whole namespace down with it — the **public API,
> including `/api/auth/login`, 502s**, not just the mesh path. `nginx`
> `depends_on: netbird: condition: service_started`, but that dependency
> cannot protect against a *post-startup* sidecar crash.

That fragility drove one hard constraint on autonomous enrollment: NetBird's
CLI treats `--setup-key` (env `NB_SETUP_KEY`) and `--setup-key-file` (env
`NB_SETUP_KEY_FILE`) as **mutually exclusive** — if both env vars merely
*exist* (even `NB_SETUP_KEY=""`), every `netbird` command aborts, which would
crash-loop the shared namespace. `deploy/netbird-enroll-entrypoint.sh` is a
thin wrapper the sidecar image runs instead of NetBird's own entrypoint:

1. Reads the wrapper-only env var `NB_ENROLL_KEY_FILE` (NetBird itself never
   sees this name).
2. Unconditionally unsets `NB_SETUP_KEY_FILE` and any *empty* `NB_SETUP_KEY`,
   so NetBird is handed exactly one key source.
3. On a fresh peer (no local enrollment marker) with no direct
   `NB_SETUP_KEY` and a configured key-file path, blocks until the gateway
   writes a key there (`EnrollGatewaySidecar` / `CreateGatewaySetupKey` mint a
   one-off, single-use, 30-day setup key in the `op-gw-portal` auto-group and
   atomically write it — 0600, temp-file-then-rename — to the shared,
   `tmpfs`-backed volume), loads it into `NB_SETUP_KEY`, and picks up the
   companion management-URL file the gateway drops alongside it.
4. Persists an enrollment marker on the **persistent** `/var/lib/netbird`
   volume so a later restart (the transient key volume is empty again)
   reconnects via the already-established WireGuard identity instead of
   re-waiting.
5. `exec`s the stock NetBird entrypoint.

An operator who prefers a static `NB_SETUP_KEY` env var is unaffected — the
wrapper skips the wait entirely when one is present.

## 10. Agent↔gateway WebSocket transport

Telemetry, system reports, and the certificate/CA doorbells travel over one
persistent WebSocket (`coder/websocket`, `wss://…/api/agent/v1/stream`),
built by `server-agent/internal/client/ws.go`'s `WSSender` and served by
`handleAgentStream`.

- **Liveness.** A missed pong from the peer is the *only* reliable signal a
  UDP-based WireGuard tunnel that silently dropped can produce — the write
  path happily succeeds into the kernel send buffer regardless. `pingLoop`
  actively sends a WebSocket ping every 30s and **blocks** up to 10s for the
  matching pong; a plain read deadline would spuriously trip on a healthy but
  data-idle connection, since `coder/websocket` answers pings internally
  inside `Read` and never surfaces them to the caller.
- **Reconnect discipline.** A dial/IO error grows the backoff exponentially
  (base 500ms, cap 30s, plus jitter); a **clean** close (1000/1001) instead
  gets a short jittered delay (500ms–2s). **Reset-on-stable**: a connection
  that stayed up ≥ 10s resets the failure count on its next drop, so one bad
  connection after a long healthy run does not inherit an already-large
  backoff.
- **Graceful shutdown.** The gateway cancels its `baseCtx` on `SIGTERM`
  *before* draining the main listener; every open agent stream's watcher then
  sends WebSocket close code `1001` (`GoingAway`), which the agent's
  `isCleanClose` recognizes — so a rolling gateway restart reconnects agents
  via the fast, un-penalized clean-close path instead of exponential backoff.
- **Doorbells, not payloads.** `cert_update`/`ca_update` frames from the
  gateway (and every successful reconnect) wake a buffered(1), non-blocking
  channel the agent's certificate/CA sync loop watches — coalescing a burst
  of either into one pending "check again," never a queue.
- **nginx location requirements.** The WS route needs
  `proxy_http_version 1.1` plus `Upgrade`/`Connection: upgrade`, which the
  server-level `proxy_set_header Connection "";` would otherwise clear.
  Because setting *any* `proxy_set_header` inside a location discards the
  whole inherited set, `/api/agent/v1/stream`'s location block must
  re-declare **all six** `X-OP-*` directives (the five internal-header
  blankings plus `X-OP-Edge-Scheme`) verbatim — see
  `gateway/deploy/nginx/locations.conf`.
- **The same location rules apply to the portal's live-transcription WebSocket, with one difference.** The
  composer's `GET /api/portal/transcription-live` (not an agent route) is upgraded by its own `location =
  /api/portal/transcription-live` block in `gateway/deploy/nginx/locations.conf` (and the mirrored copy in the k8s
  `nginx-configmap.yaml`): `proxy_http_version 1.1`, `Upgrade`/`Connection: upgrade`, the same six `X-OP-*` directives
  re-declared verbatim (any `proxy_set_header` there discards the inherited set), `proxy_buffering off` and
  `proxy_read_timeout 3600s` (the idle limit of an upgraded connection, which must never be shorter than the gateway's
  own idle watchdog and ping). **`Host` is `$http_host`, not `$host`**: the gateway guards a browser upgrade, which
  cannot carry the CSRF header, with coder/websocket's default same-origin check, which compares the `Origin` header's
  host **and port** with the `Host` it sees. `$host` drops the port, so a gateway published on a non-default port
  (the compose files publish `:8080` and `:8443`) would see `gateway.example` against `Origin:
  https://gateway.example:8443` and refuse every upgrade with `403`; `$http_host` forwards the browser's `Host` as sent.
  (The agent stream keeps `$host`: its clients are agents, not browsers, and send no `Origin` to compare.) The Vite dev and preview proxy gets a dedicated
  `ws: true` context for the path, for the same reason without `changeOrigin`. The portal WebSocket's loopback to
  `/v1/audio/transcriptions/live` stays inside the gateway process and never passes through nginx. The bearer
  `/v1/audio/transcriptions/live` (and its `/openai/` alias) is a chunked, full-duplex POST and has its own regex
  location (`proxy_request_buffering off`, `proxy_buffering off`, `client_max_body_size 0`, a body timeout as long as
  the stream); **a Kubernetes Ingress in front buffers request bodies per Ingress, not per path**, so the shipped
  `ingress.yaml` does not stream that endpoint full-duplex, and a dedicated Ingress for the two paths is the follow-up
  ([ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once), [Deployment View §7.3](../07-deployment-view.md#73-kubernetes)).
- **Voice Chat's WebSocket is a third copy of the same location, with two requirements that are not location-level.**
  The portal's `GET /api/portal/voice-chat` is upgraded by its own `location = /api/portal/voice-chat` block (in
  `gateway/deploy/nginx/locations.conf`, the mirrored k8s `nginx-configmap.yaml` and the edge-proxy configuration the
  Certificates page generates): the live-transcription block again, directive for directive. That is `Upgrade`/`Connection:
  upgrade`, the `X-OP-*` directives re-declared verbatim (six in the static `locations.conf` and ConfigMap, four in the
  generated edge configuration, which carries no `X-OP-Edge-Self-Probe` or `X-OP-Edge-Scheme`), `Host $http_host` for
  the same same-origin reason, `proxy_buffering off` and `proxy_read_timeout 3600s`. The ticket rides the upgrade as a
  `Sec-WebSocket-Protocol` value, which is one header line, and a voice ticket seals three routing targets (up to 7 KiB;
  the mint refuses a larger one). nginx caps one header line at one `large_client_header_buffers` buffer, 8k by default,
  so every server block sets **`large_client_header_buffers 4 16k`**, a directive that is valid only at `http` and
  `server` level, which is why it is not in the location. The ticket mint `POST /api/portal/voice-chat-ticket` blocks on the co-load gate for up to
  `OP_AI_GATEWAY_VOICE_COLOAD_TIMEOUT` (120 s by default) and has no location of its own: it rides `location /api/` and
  inherits the server-level 3600 s read timeout, which nginx's 60 s default would otherwise cut short; so does the portal's section re-synthesis
  `POST /api/portal/voice-chat-synth` (issue #324), which can wait on a speech model's cold start. The Vite dev and
  preview proxy gets a `ws: true` context for the path, anchored (`^/api/portal/voice-chat(?:\?|$)`) so it does not also
  catch the ticket path or the synthesis path. The portal-side loopbacks of the orchestration stay inside the gateway process and never pass
  through nginx ([ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate), [Deployment View §7.3](../07-deployment-view.md#73-kubernetes)).

**One registration table, two muxes.** Every agent endpoint — including the
three the [agent-managed model runtime](agent-runtime-manager.md) adds
(`GET /api/agent/v1/features`, `GET /api/agent/v1/runtime-config`,
`POST /api/agent/v1/runtime-report`) — is declared in the gateway's single
`agentRoutes` table, which is what serves each of them on *both* listeners: on
the public mux behind the runtime `netbird_only` gate (§6.1), and on the
dedicated agent mux ungated. The dual-mux-plus-gate arrangement is invisible from
a handler's own file, so an endpoint registered directly on one mux is either
unreachable by agents or unexpectedly public.

That runtime feature also puts one *new* listening port on the AI-server side of
the mesh: the agent's model-runtime router. It **authenticates nothing**, the
gateway supplies only its port, and its shipped default binds all interfaces —
so on a mesh deployment `runtime_router_bind` / `OP_AGENT_RUNTIME_ROUTER_BIND`
should be set to the server's own mesh IP (or `127.0.0.1`). See
[Agent-Managed Model Runtime §4.6](agent-runtime-manager.md).

## 11. Configuration reference

| Env var | Default | Governs |
|---|---|---|
| `OP_AI_GATEWAY_AGENT_ADDR` | unset | Explicit agent-listener bind (overrides peer autoselect). |
| `OP_AI_GATEWAY_AGENT_PORT` | `8081` | Plain/combined agent-listener port. |
| `OP_AI_GATEWAY_AGENT_TLS_SEPARATE` | `false` | Env-fallback for `cert_mesh_tls_mode` when unset in settings. |
| `OP_AI_GATEWAY_AGENT_TLS_ADDR` / `_PORT` | unset / `8443` | Dedicated TLS agent-listener bind (separate mode). |
| `OP_AI_GATEWAY_NETBIRD_KEY_FILE` | unset | Shared setup-key file path — presence enables sidecar self-enrollment (§9). |
| `OP_AI_GATEWAY_NETBIRD_SYNC_INTERVAL_SECONDS` | `60` (floor 30) | Fallback/env cadence for both reconcile loops (§4). |
| `OP_AI_GATEWAY_NETBIRD_TOKEN_ROTATE_BEFORE_DAYS` | `14` | Auto-rotation threshold for the admin PAT (§3); `0` disables. |
| `NB_ENROLL_KEY_FILE` (sidecar) | `/shared/netbird-setup-key` | Must equal the backend's key-file path (§9). |

See [Configuration](configuration.md) for the full variable list.

## 12. RPC cluster policies (`op-gw-rpc`)

A llama.cpp RPC cluster ([ADR-096](../09-architecture-decisions.md#adr-096--llamacpp-rpc-cluster-mode-the-gateway-starts-members-first-and-stays-off-the-data-path-transport-and-network-are-chosen-per-cluster),
[Agent-Managed Model Runtime §3.7](agent-runtime-manager.md#37-the-gateways-half-of-a-cluster))
on the `mesh` network dials its members at their **mesh IPv4**, which the peer
sync stores per server (`ai_servers.netbird_ip`, written with the domain, peer
id and connected flag, and cleared when the peer linkage is cleared or the
server's NetBird flag is turned off). Only these targeted writes set it: the
full-row server update leaves it, so a portal save from an older read cannot
bring back an address the sync has since replaced. A server
takes part in a mesh cluster only with NetBird on, a tracking group and a known
mesh IP. A `lan` cluster uses no NetBird state: it reaches each server at its
**effective LAN address** (`LANResolutionOf`, `service_lan_address.go`),
derived from the server row alone, its LAN address source (`lan_source`) and
the interface list its agent last reported (`lan_interfaces`), so a gateway
that has just restarted derives clusters before any agent reconnects:

- **The source** is `lan_source`; a row without one (written before migration
  116) reads as `manual` when it has a `lan_address`, else as `auto`.
- **`manual`**: the typed `lan_address` (an IPv4 literal). Without one the
  server resolves as before: its `Domain` when it is not NetBird-enabled, else
  no address.
- **`interface`**: the first IPv4 of the reported interface whose id is
  `lan_interface_id`, else of the one whose name is (a choice made while the
  agent reported name ids still resolves once its ids become keyed). When the
  chosen interface is missing from the report, the resolution marks a
  **fallback** and uses the `auto` pick; with no candidate at all, a
  non-NetBird server's `Domain`, else no address.
- **`auto`**: a server that is not NetBird-enabled and has a `Domain` keeps
  dialing its `Domain`, even once its agent reports interfaces, so upgrading
  the agent neither moves its address nor relaunches its clusters. Otherwise
  the agent's preferred interface, else the first non-virtual one, else no
  address.

An address in `100.64.0.0/10` or equal to the server's `netbird_ip` is never a
candidate, whatever the stored list carries. An unreadable stored list reads as
not reported. A NetBird-enabled server therefore needs either a reported LAN
interface or a `manual` `lan_address` in a `lan` cluster: the peer sync
rewrites its `Domain` to the NetBird DNS name.

The effective address is what the head dials, what the save check
(`runtime_spec.cluster_lan_address_required`) requires, and, with
`lan_bind_only`, the only address the member listens on. A bind-only member
whose chosen interface is missing is withheld
(`runtime.cluster_lan_interface_missing`) instead of listening on the fallback,
which may be a wider network; an unknown address is never widened to
`0.0.0.0`. As a **head**, a server on an `interface` or `auto` source
identifies itself to its members with every reported IPv4 (deduplicated, in
numeric order, fallback included), since a multi-homed head may reach a member
through another NIC; a `manual` head with exactly its `lan_address`, and a head
on its `Domain` with the name the member agent resolves.

**One managed policy per member server.** While `manage_policies` is on, Loop B
also reconciles the `op-gw-rpc-<member server id>` family
(`service_netbird_rpc_policies.go`), against the same `ListPolicies` snapshot
and under the same lock as the other families. Each policy holds one
accept / TCP / unidirectional rule per grant: from a head server's tracking
group to the member server's tracking group, on that member's RPC port
(direct) or relay port (relay) only, so another head on the mesh cannot reach
it. Grants are deduplicated and sorted so the desired policy is stable, and the
drift check accepts exactly those rules and the managed description, nothing
else. The family covers every `mesh` cluster the runtime documents carry, in
either transport, with no per-server include or exclude: a cluster the
derivation withholds (a member that withdrew its consent or turned RPC
membership off, no matching binary, …) runs nowhere and gets no grant. The
pass derives each cluster as no particular server's document, so after a
gateway restart a peer agent counts by its last reported version and a running
cluster keeps its grants. A policy whose server has no such member any more is
deleted. The prefix is deliberately not `op-gw-access-`, so the status
endpoint's managed-policy count does not count these. A write that touches a
cluster (a spec saved or deleted that was or becomes a head or has members, a
member spec a head uses, an application edit or delete or a server delete on a
server that takes part in a cluster) also runs the pass synchronously, and a cluster start runs it first, so a head that was just saved
can reach its members before it starts; a write that touches no cluster never
waits on NetBird for it. A written policy is not in force at once: NetBird
distributes a new or changed policy to the peers asynchronously. Every pass --
a save's, a fleet pass, a cluster start's -- therefore records, per member
server, when it last wrote that server's policy, and keeps the record for a
**15 s settle window**. A write NetBird answered with an ambiguous error
(a timeout, a transport failure, a 5xx, an unreadable answer) counts, since it
may have landed; a definite refusal (a 4xx such as a stale group id) changed
nothing and does not. The pass run before a mesh cluster start returns the
writes still inside the window, its own and earlier passes', and when one
grants a member of that cluster the orchestration starts the head only once
15 s have passed since the latest such write, letting the members start
meanwhile ([Runtime View §6.9](../06-runtime-view.md#69-llamacpp-rpc-cluster-members-first-start)).
So a start right after the save that switched a cluster to `mesh` waits for
the rest of the window although its own pass finds the policy already in
place, and a start after the window does not wait. Without the wait the
head's first connect to a member's mesh IP ran into a grant that had not
arrived yet and hung until the TCP connect timed out. Records of servers
that no longer exist, and those past the window, are dropped. A store error
skips the whole pass rather than deleting policies of clusters it failed to
read.

**NetBird policies only allow; the `Default` policy decides what they are worth.**
While NetBird's built-in `Default` (all-to-all) policy is enabled, a member's
port is open to the whole mesh whatever the managed rule says. Every policy pass
therefore records what it saw of `Default` in the system setting
`netbird_default_policy_state` (`{"state":"enabled"|"disabled"|"unknown","at":…}`,
rewritten only on a change, so `at` is when the state was first seen; an absent
`Default` counts as disabled, since then nothing allows all traffic). The
consequences:

- **`direct` transport on the mesh** is offered and pushed only while the
  gateway manages policies, deny-by-default is on and enforced, and the last
  pass saw `Default` disabled; a save without that is refused
  (`runtime_spec.cluster_direct_unavailable`), and `unknown` (no pass yet) counts
  as not disabled.
- **A drift to `enabled`** withholds every direct mesh cluster from the runtime
  documents. Before those documents are pushed (which would remove the members
  under running heads), the gateway stops each such cluster head first, on a
  goroutine of its own with its own deadline, never under the policy lock.
- **The three switches cannot be turned off under a direct mesh cluster.** A
  system settings save that turns `manage_policies`, deny-by-default or its
  enforcement from on to off while one exists is refused
  (`settings.netbird_direct_cluster_exists`); saving a switch that is already
  off, or leaving it on, never is.
- **`relay` transport on the mesh needs none of this.** The relay's allowlist
  (the head's mesh IPv4, checked before a byte is read) is the gate; with
  deny-by-default off the portal only warns
  (`cluster_relay_mesh_deny_by_default_off`). Without policy management the
  operator adds the head → member rule by hand
  ([`gateway/deploy/README-netbird.md`](../../../gateway/deploy/README-netbird.md) §6);
  until it exists the head's pre-exec probe answers
  `runtime.cluster_member_unreachable`.

**What a mesh cluster trusts.** WireGuard binds a packet's inner source address
to the sending peer's key, so the allowlist and the policy amount to peer
authentication only while the head's mesh IP carries the head host's own
traffic. A head that is a NetBird **routing peer** or a masquerading exit node
lets the network it routes reach the members under its mesh IP, unseen by the
gateway: heads must not route networks, or the operator accepts that. In direct
mode the policy is the only gate, so a manually widened policy or an extra peer
in the head's tracking group reaches the member; the drift check, the refusal
above and the member's breach reports (by member position in the head's
`cluster_status`) limit, but cannot prevent, that.

## 13. Storage copy policies (`op-gw-storage`)

A storage copy ([Storage Servers §16](storage-servers.md#16-copy-jobs)) on the `mesh`
path has the **target** AI server dial the storage server's listener, which under
deny-by-default needs an allow rule the gateway manages itself. While `manage_policies` is
on, the pass in `service_netbird_storage_policies.go` reconciles one policy per storage
server, `op-gw-storage-<storage server id>`, against the same `ListPolicies` snapshot and
under the same lock (`policyMu`) as the other families. It runs at the end of Loop B and of
the synchronous server reconcile, alongside the `op-gw-rpc` pass.

- **Rules.** One accept / TCP / unidirectional rule per target, from the target's tracking
  group to the storage server's tracking group, on the storage server's reported
  `listen_port` only. Grants are deduplicated (several copies of one target share one) and
  sorted, so the desired policy is stable; the drift check accepts exactly those rules
  and the managed description, nothing else.
- **Which copies need a rule.** Copies **on the mesh path**: both servers
  NetBird-enabled with a tracking group and a known mesh address (the cluster rule), and a
  storage server whose listener is reachable. A copy on the LAN path, or whose servers are
  gone, gets none. A copy needs its rule while it is `queued` or `running`, and for
  `StorageCopyPolicyLinger` = **24 h** after it finished, **only if it started** (a copy
  cancelled while queued never used the path and does not linger). The linger is measured from
  the job's finish. The pass reads active copies without a row cap and the finished ones with a
  store query of their own (`StorageCopyJobsFinishedSince`: kind `copy`, started, finished
  since the cut-off), so a long-running copy is never dropped by a newest-first limit.
- **Fallback and triggers.** For an active copy whose fresh derivation fails (the
  listener's port is missing, or a server lost its mesh address), the pass falls back to the
  copy's last good mesh derivation for up to the 5-minute `CopyDerivationGrace`, so a
  one-sample blip does not delete the rule under a running copy; after the grace the rule
  goes and the copy fails. A change of a storage server's capability digest (the listener
  coming up, a port or TLS change) starts a background pass; creating copies runs the pass
  synchronously **before** the jobs are released, so the rule exists when the target first
  connects, with the usual NetBird distribution delay as the first connect's retry window
  (the target retries `404 copy.grant_unknown` and connection errors for 5 minutes).
- **Naming and isolation.** The prefix is deliberately **not** `op-gw-access-`, so the
  status endpoint's managed-policy count does not count these, and it differs from
  `op-gw-rpc-` and `op-gw-mirror-`, so the four families never delete each other's policies: each pass only
  reads, rewrites and deletes the policies whose name carries its own prefix (a
  `op-gw-storage` name without the dash, manual policies and `Default` are left alone). A
  policy whose storage server has no rule any more is deleted, and so is a duplicate of one
  name.
- **Errors.** Best-effort, Debug-logged. A store error skips the whole pass rather than
  deleting policies of copies it failed to read. A pass triggered by a request or a capability
  change runs on a context detached from the caller's, bounded by 30 s.

Without policy management the operator adds the target-to-storage-listener rule by hand,
as for RPC members.

## 14. Storage mirror policies (`op-gw-mirror`)

An AI server's mirror forwarder, and a storage server routing a prefill run or taking a fill
from a peer, dial a storage server's listener for `/v1/mirror/`
([Storage Mirror](storage-mirror.md#13-netbird-and-the-trust-model)). While `manage_policies`
is on, the pass in `service_netbird_mirror_policies.go` reconciles one policy per storage server
that serves a mirror source, `op-gw-mirror-<storage server id>`, against the same
`ListPolicies` snapshot and under the same lock as the other families. It shares the rule
derivation, drift check and naming code of the `op-gw-storage` family
(`service_netbird_rule_family.go`).

- **Rules.** One accept / TCP / unidirectional rule per client, from the client's tracking
  group to the storage server's tracking group, on the storage server's reported `listen_port`
  only; deduplicated and sorted, so the desired policy is stable.
- **Who gets a rule.** An AI server (role `ai`) whose assigned profile holds a source the
  storage server serves and that is not known to lack `mirror_client`, and every other storage
  server that serves any source (it holds a peer key). A server needs no rule to itself. Both
  ends must be mesh-ready (NetBird-enabled, a tracking group, a mesh address) and the storage
  server's listener reachable. A storage server counts as serving while it holds the storage
  role and is not known to lack `mirror_serve`.
- **No linger.** Unlike copies, mirror reads are not jobs: a rule exists exactly while the
  assignment and the served sources exist.
- **Triggers.** The end of Loop B, the synchronous server reconcile, every mirror config write
  (sources, profiles, a storage server's settings, an AI server's assignment),
  `NotifyMirrorDependents` (a change of a storage server's listener block or of its
  `mirror_serve` declaration) and a server delete start a pass. Role and group changes apply at the next full sync,
  the same as the storage family.
- **Naming and errors.** As for `op-gw-storage`: only policies with the `op-gw-mirror-` prefix
  are read, rewritten or deleted; a policy whose storage server needs no rule any more is
  deleted. Best-effort and Debug-logged; a store error skips the whole pass.

Without policy management the operator adds the client-to-storage-listener rules by hand.

## Related chapters

- [Certificates & TLS](certificates-tls.md) — the mesh-TLS listener's
  certificate material, the internal CA, and the agent-side TLS proxy that
  rides on top of this mesh.
- [Security, Authentication & Authorization](security-auth-rbac.md) — agent
  bearer tokens and the RBAC scopes guarding the NetBird settings endpoints.
- [Telemetry, Usage Analytics & Observability](telemetry-usage-observability.md) —
  the agent telemetry this transport carries and the presence/reachability
  registries it feeds.
- [Deployment View](../07-deployment-view.md) — the compose/Kubernetes
  topologies this chapter's sidecar section assumes.

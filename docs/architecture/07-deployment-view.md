# 7. Deployment View

How OnPrem AI Gateway is packaged and run. Configuration details are in the
[Configuration reference](reference/config-env.md).

## 7.1 Images

Built from the `gateway/` build context (`gateway/deploy/`):

| Image | Base | Contents |
|---|---|---|
| **backend** (`Dockerfile.backend`) | `gcr.io/distroless/static-debian13:nonroot` | The static, CGO-free `op-ai-gateway` binary; a `/data` volume; the baked `deploy/themes/` at `/themes`; a `-healthcheck` subcommand for the container HEALTHCHECK (no shell in distroless). |
| **frontend** (`Dockerfile.frontend`) | nginx | The built SPA served under `/portal/`, reverse-proxying backend paths (path-split mirrors the Vite dev/preview proxy: `/portal/*` → SPA, backend paths → gateway, `/` → `/portal/`). |
| **agent-builder** (`Dockerfile.agent-builder`) | golang | One-shot cross-compiler that produces the `server-agent` and `gateway-connect` binaries offered for download ([§7.7](#77-gateway-connect-distribution)). |
| **netbird sidecar** (`Dockerfile.netbird`) | NetBird client | The stock client plus a small entrypoint wrapper that accepts a setup key at runtime via a shared-volume file. |

## 7.2 Docker Compose

```mermaid
flowchart TB
    subgraph host["Docker host"]
        web["web (nginx + SPA)"]
        backend["backend (op-ai-gateway)"]
        db[("db: postgres:17-alpine")]
        nb["netbird sidecar (optional)"]
        gwdata[("gwdata volume")]
        certs[("certs volume")]
    end
    users["Users / clients"] --> web --> backend
    backend --> db
    backend --- gwdata
    backend --- certs
    backend -. shares netns .- nb
```

- `docker-compose.yml` — `web` + `backend` + `db` (PostgreSQL), with the backend
  sharing the NetBird sidecar's network namespace for the mesh. The backend waits
  for `db` to be healthy and auto-migrates the schema on startup.
- `docker-compose.no-netbird.yml` — the same stack without the NetBird sidecar;
  the backend runs in its own network namespace and nginx proxies straight to it.
- Volumes: `gwdata` (state), `certs` (edge certificate delivery, shared with the
  web tier for bootstrap), plus agent-binary and PostgreSQL data volumes.
- External themes: `deploy/themes/` is baked into the image at `/themes`; a host
  directory can be mounted over it (`- ./themes:/themes:ro`) to add or override
  operator themes without rebuilding. See
  [Theming](cross-cutting/theming-and-i18n.md).

## 7.3 Kubernetes

- `gateway/deploy/k8s/` — a Kustomize base: the gateway pod (NetBird sidecar +
  gateway backend in one pod), a public `web` tier, PostgreSQL, ClusterIP
  services, an Ingress fronting the public surface only, NetworkPolicies, PVCs, and
  ConfigMaps/Secrets.
- `gateway/deploy/k8s-no-netbird/` — a Kustomize overlay (`resources: ../k8s`) that
  removes the NetBird sidecar (no `NET_ADMIN`/`SYS_ADMIN`, no `/dev/net/tun`) and
  patches the config accordingly.
- The public Ingress exposes only the public/edge surface; the portal/admin and
  agent/mesh surfaces are separate.
- **Live transcription needs two nginx locations, and one Ingress caveat.** The bundled nginx (the compose
  files' `nginx/locations.conf`, mirrored in the k8s `nginx-configmap.yaml`) carries a WebSocket-upgrade location for
  the portal's `/api/portal/transcription-live` (its `Host` is `$http_host` so the port survives the gateway's same-origin
  check, [Networking & Mesh §10](cross-cutting/networking-mesh.md#10-agentgateway-websocket-transport)) and a full-duplex, unbuffered location for the bearer `POST /v1/audio/transcriptions/live` and its
  `/openai/` alias (`proxy_request_buffering off`; a body timeout as long as the stream). The portal WebSocket works
  through the Ingress, which already upgrades WebSockets. ingress-nginx, however, **buffers request bodies per Ingress,
  not per path**, so the shipped `ingress.yaml` does **not** stream the bearer endpoint full-duplex: a live PCM
  stream would be held back until it ended. Setting `nginx.ingress.kubernetes.io/proxy-request-buffering: "off"` on the
  shared Ingress would unbuffer every upload through the host, so the follow-up is a **dedicated Ingress for those two
  paths** carrying the annotation (`gateway/deploy/k8s/README.md` has the note; [ADR-073](09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once), [Risks & Technical Debt §11.4](11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).
- **Voice Chat adds one more nginx location and two requirements that are not location-level.** The same bundled nginx
  files carry a WebSocket-upgrade location for the portal's `/api/portal/voice-chat`, the live-transcription location
  again (`Host $http_host`, a 3600 s idle limit); it works through the Ingress for the same reason. The two
  requirements are server-level. **`large_client_header_buffers 4 16k`** is set in both server blocks, because the
  single-use ticket rides one `Sec-WebSocket-Protocol` header line of up to 7 KiB (it seals three routing targets, where
  the live-transcription ticket seals one) and nginx's 8k default would leave under 1 KiB of margin. A **read timeout of
  at least `OP_AI_GATEWAY_VOICE_COLOAD_TIMEOUT`** (120 s by default) covers the ticket mint `POST
  /api/portal/voice-chat-ticket`, which waits on the model co-load gate: it has no location of its own and rides
  `location /api/` on the server-level `proxy_read_timeout 3600s` (the Ingress's is 3600 s too), as does the portal's
  section re-synthesis `POST /api/portal/voice-chat-synth` (issue #324), whose first synthesis can wait on a model's cold start. ingress-nginx's own
  header buffer is a controller-global ConfigMap key, not an annotation (`gateway/deploy/k8s/README.md`).
  `gateway/deploy/nginx-config.test.sh` pins all three ([ADR-078](09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate), [Networking & Mesh §10](cross-cutting/networking-mesh.md#10-agentgateway-websocket-transport)).
- **The realtime WebSocket needs two exact-match nginx locations.** `/v1/realtime` and its `/openai/v1/realtime` alias
  (`locations.conf`, mirrored in the k8s `nginx-configmap.yaml`) forward `Upgrade` and `Connection` to the gateway over
  HTTP/1.1, set `proxy_read_timeout` and `proxy_send_timeout` to 3600 s so the gateway's own 15-minute idle limit is the
  fuse, and re-declare the full header set, the `X-OP-*` blankings included, because a `proxy_set_header` in a location
  discards the inherited ones. `/v1/realtime/` with a trailing slash is not upgraded. `ingress.yaml` carries the 3600 s
  timeouts for the Kubernetes path, and a custom proxy must upgrade WebSockets on both paths
  ([ADR-104](09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy), `gateway/deploy/nginx-config.test.sh` pins the locations).
- **Storage uploads need one nginx location and a single gateway process.** The browser sends a
  package in chunks of at most 8 MiB to `PUT /api/portal/storage-servers/{id}/uploads/{job}/files/{index}`,
  and the gateway streams each chunk to the storage agent's listener without storing it
  ([ADR-134](09-architecture-decisions.md#adr-134--upload-bytes-stream-chunk-by-chunk-through-the-gateway-to-a-per-session-secret-storage-listener-and-are-never-stored-there)).
  The bundled nginx (`nginx/locations.conf`, mirrored in the k8s `nginx-configmap.yaml`) carries a regex
  location for it, `client_max_body_size 9m` (one chunk plus slack, never a whole file) and
  `proxy_request_buffering off` (a chunk reaches the gateway as it arrives instead of being spooled to
  nginx's disk); the server-level `proxy_set_header` set is inherited. `gateway/deploy/nginx-config.test.sh`
  pins all three. The shipped `ingress.yaml` sets `proxy-body-size: "0"`, so a chunk passes, but it leaves
  `proxy-request-buffering` at ingress-nginx's default (per Ingress, not per path), so each chunk is buffered
  there before the gateway sees it: uploads work, with the chunk's bytes arriving at the gateway only once
  it is complete. The storage state in the gateway's memory (listing cache, chunk times, last inventories,
  progress) is why the gateway stays `replicas: 1`
  ([Storage Servers §15](cross-cutting/storage-servers.md#15-runtime-state-and-the-single-gateway-process)).

## 7.4 Listeners

The gateway runs distinct listeners with independent enforcement:

| Listener | Purpose | Auth / TLS |
|---|---|---|
| **Public** (`OP_AI_GATEWAY_ADDR`) | Inference APIs, portal/system APIs, SPA path-split target | Bearer / session+CSRF; **edge TLS** (public ACME) |
| **Agent / mesh** (`OP_AI_GATEWAY_AGENT_ADDR` / optional separate `AGENT_TLS_ADDR`) | `/api/agent/v1/*` telemetry, cert, proxy-routes, stream | Per-server **agent token**; **mesh mTLS** from the internal CA |
| **Health** | `/healthz` and the `-healthcheck` subcommand | none |

The agent endpoints are registered on both the public mux and the agent/mesh mux;
per-listener behavior (mesh observation, mesh-only enforcement) is threaded through
request context. See [Certificates & TLS](cross-cutting/certificates-tls.md).

## 7.5 Server-Agent deployment

The agent is a single binary per OS (Linux/Windows/macOS), downloadable from the
gateway (`/api/portal/agent-binaries`, served from the `agent-builder` output). It
is configured with `OP_AGENT_GATEWAY_URL` and a per-server `OP_AGENT_TOKEN`
(minted/rotated in the portal), plus optional certificate and metrics settings. It
runs unprivileged where possible, collecting the richest telemetry each platform
allows. See [Telemetry](cross-cutting/telemetry-usage-observability.md).

**Storage role.** With `storage_binaries_dir` or `storage_models_dir` configured the agent also runs an
HTTP listener (`storage_listen_port`, default 8700) that receives chunked uploads from the gateway and keeps
the packages, their manifests and per-job staging inside those directories. It serves TLS from the
gateway-issued leaf (`cert_dir`) once one is loaded and otherwise plaintext only between NetBird mesh or
loopback peers; the gateway's access policy opens the port while the role is effective
([Storage Servers §4 and §9](cross-cutting/storage-servers.md#9-the-storage-listener)).

**Optional host service for Proxmox VE.** On a hypervisor host the same binary
can run as a systemd service in `server-agent hostpower` mode. It reads the
host's RAPL package energy, `/proc/stat` and the QEMU VM cgroups, and writes a
per-VM synthetic powercap tree under `/var/lib/op-hostpower/<vmid>` that a
guest mounts over virtiofs (`cache=never`). The recommended setup maps the VMs
to a read-only bind mount of that directory (for example
`/run/op-hostpower-ro`, established from fstab before PVE autostarts VMs), so a
guest cannot write into its share, and runs the unit with `ProtectSystem=strict`,
`ReadWritePaths` limited to the out directory (and the TLS directory below), `NoNewPrivileges` and
`PrivateTmp`, and with `StateDirectoryMode=0700`. A guest receives its counter over
virtiofs (Linux tree `<vmid>/intel-rapl:0`, Windows tree `<vmid>/windows/intel-rapl_0`)
or over HTTP: with `-listen <bridge-address>:9873` the service serves `GET /v1/energy`
on the host's address on the VM bridge (off unless set), identifying the VM by the
`tap<vmid>i<n>` interface the connection entered (MAC mode, needs `CAP_NET_RAW`) or by
a per-VM token whose SHA-256 sits in `/etc/op-hostpower/tokens.json` (`0600`, managed
with `server-agent hostpower token`). With `-tls` the endpoint is HTTPS (TLS 1.3) with
a self-signed certificate the service generates on first start under
`/var/lib/op-hostpower-tls/` (a second `StateDirectory`, kept out of the out directory
the guests' shares come from), and a guest with `hostpower_tls_fingerprint` accepts
only that certificate ([ADR-118](09-architecture-decisions.md#adr-118--hostpower-http-over-tls-13-with-a-self-signed-server-certificate-the-guest-pins-by-sha-256)).
It is not an enrolled agent: it has no gateway
token and never contacts the gateway; its only listener is that optional HTTP endpoint
([ADR-115](09-architecture-decisions.md#adr-115--vm-cpu-power-via-a-host-attributed-synthetic-rapl-tree-over-virtiofs),
[ADR-116](09-architecture-decisions.md#adr-116--hostpower-transports-a-colon-free-windows-virtiofs-tree-and-an-http-endpoint-that-identifies-the-vm-by-bridge-port-or-per-vm-token)).

**Optional privileged helper on bare-metal Linux.** The agent starts gateway-supplied
model runtimes, so on Linux it is meant to run as an ordinary user (the README's
example unit: `User=op-agent`, `After=`/`Wants=op-agent-helper.service`). The two
root-only sources it would then lose, RAPL `energy_uj` and the SMBIOS DIMM table, come
from a second systemd service running the same binary as root in
`server-agent helper -agent-user op-agent` mode (`op-agent-helper.service`). Systemd's
`RuntimeDirectory=op-agent-helper` creates the dedicated socket directory; the helper
sets it to `0750` and the socket `/run/op-agent-helper/agent.sock` to `0660`, both
`root:<agent group>`, and serves only the agent uid (`SO_PEERCRED`). It starts no
process, opens no network socket and has no gateway contact; the example unit adds
`NoNewPrivileges`, `ProtectSystem=strict`, `PrivateNetwork`,
`RestrictAddressFamilies=AF_UNIX` and a system-call filter denying `execve`, whose
capability and system-call sets are unverified until the pending hardware acceptance.
The agent finds the socket by default (`helper_socket`); a root agent never uses it.
On a Proxmox host it runs next to `op-hostpower.service`, independently
([ADR-117](09-architecture-decisions.md#adr-117--a-root-only-agent-helper-serves-rapl-counters-and-dimms-over-a-peer-checked-unix-socket-so-the-linux-agent-runs-unprivileged)).

**An AI server that is a llama.cpp RPC cluster member opens one more listener per
member** ([ADR-096](09-architecture-decisions.md#adr-096--llamacpp-rpc-cluster-mode-the-gateway-starts-members-first-and-stays-off-the-data-path-transport-and-network-are-chosen-per-cluster)).
Every other managed process binds loopback behind the agent's router; a member's
`ggml-rpc-server` (direct transport) or the agent's relay in front of it (relay
transport) listens on a port the gateway allocates from **26000–26999** on that
server (below every default ephemeral range, so no process that lets the kernel
pick its port ever holds it), bound to the server's mesh IPv4 in a `mesh` cluster, and in a `lan`
cluster to every interface or, with `lan_bind_only`, to the server's
effective LAN address (its manual `lan_address` or its chosen agent-reported
interface's IPv4). A host firewall must let the head's host reach that port; in a
mesh the gateway's managed `op-gw-rpc-<server id>` NetBird policy grants exactly
that ([`gateway/deploy/README-netbird.md`](../../gateway/deploy/README-netbird.md)
§6.1). The member's agent needs `ggml-rpc-server` (and the head's agent
`llama-server`) of **one** llama.cpp build in its local binary allowlist, which
its inventory then reports, and `config_files_dir` for a member's tensor cache
(`cache_enabled`).
The head itself needs nothing new: it dials out to its members.

## 7.6 Startup & background work

On startup the gateway loads configuration (env-first), opens the store, applies
pending migrations (when `OP_AI_GATEWAY_AUTO_MIGRATE` is on), seeds the bootstrap
admin/token if configured, loads external themes, and starts background
reconcilers: certificate renewal/reconcile, NetBird token auto-rotation, energy
reconciliation, availability/telemetry retention pruning (closed RPC cluster
sessions included), (opportunistic) benchmark scheduling, and the cluster
reconciler, which every 30 s, at boot and whenever a runtime document was pushed
or a head exited starts the llama.cpp RPC cluster heads that should be up
([Agent-Managed Model Runtime §3.7](cross-cutting/agent-runtime-manager.md#37-the-gateways-half-of-a-cluster)).

## 7.7 gateway-connect distribution

`gateway-connect` ([§5.5](05-building-block-view.md#55-level-2--gateway-connect-components))
runs on colleagues' workstations, not on the gateway host. It reaches the
gateway only through its normal API address.

**Build.** The `agent-builder` image (`BUILD_AGENTS` gate, `gateway/deploy/build-agents.sh`)
cross-compiles the module for the same six targets (linux, darwin, windows ×
amd64, arm64) as the agent, with `CGO_ENABLED=0` and the version from
`gateway-connect/internal/version`. Output goes to `<agent binary dir>/connect/`
with its own `manifest.json` (key `version`, same schema as the agent
manifest). The agent output is unchanged. When the directory is absent the
portal shows an empty state, but the config download still works.

**Routes** (`internal/gateway/connect_binaries.go`; full table in
[HTTP API Surface](reference/api-surface.md)):

| Route | Auth | Serves |
|---|---|---|
| `GET /api/portal/connect-binaries` | session, `gateway:use` | manifest and the gateway URL |
| `GET /api/portal/connect-binaries/{os-arch}` and `/config` | session, `gateway:use` | one binary (whitelisted `os-arch`) or `gateway-connect.json` |
| `GET /api/connect/v1/download/{os-arch\|manifest\|config}` | `Authorization: Bearer <API token>` with `gateway:use` | the same, for `curl`/PowerShell |

The token route is registered on the main mux only and is **not** behind the
NetBird agent gate (`NetbirdAgentDownloadOnly` concerns server-agents):
workstations are not on the mesh. A service token with only `llm:invoke` gets
403.

**Config URL.** `gateway-connect.json` (`schema`, `gateway_url`,
`auth_scheme`) is generated per response and never carries a token or user
identity. The URL is the origin (`scheme://host[:port]`) of `config.PublicURL`:
its path is dropped, because the documented deployments set it to the portal
URL (`…/portal`) and the tool adds its own API paths. That origin is used when
it carries no userinfo, query or fragment, is HTTPS (or HTTP on a loopback
host), is not the shipped default `http://localhost:8080` (with or without a
path, so `http://localhost:8080/portal` counts as unset too), and — for a
loopback host — the request itself comes from a loopback origin (a remote
client cannot use `localhost`). Otherwise the origin the caller used to reach
the portal is used whenever it carries no path and is HTTPS (or HTTP on a
loopback host). The default-value exclusion applies to `PublicURL` only: a
user who opens the default deployment's portal on the gateway host
(`http://localhost:8080/portal`) reaches the gateway under exactly that origin
and gets it in the file. A loopback HTTP request origin counts only for a
request that carries none of `X-Forwarded-For`, `X-Forwarded-Proto` and
`Forwarded`, i.e. that reached the backend directly (a published backend port,
`make run-gateway`): the origin's host is the request's `Host`, and a proxy
that forwards `Host: localhost:8080` (`proxy_pass` without
`proxy_set_header Host`) would otherwise hand remote users a localhost config.
Behind a proxy, including the bundled nginx, which sets both `X-Forwarded-*`
headers, a loopback request origin is therefore never used: a browser on the
gateway host that opens the bundled stack at `http://localhost:8080/portal`
gets no config download (forwarding the original `Host` does not change that,
the host stays loopback). Such deployments set `OP_AI_GATEWAY_PUBLIC_URL` to a
non-default value; colleagues can always pass `--url` or type the URL instead.
If neither qualifies the endpoint answers
`409 connect.gateway_url_unavailable` and the portal shows a notice instead of
the config button. The request origin is the `Host` header with the scheme from
the first comma-separated entry of `X-Forwarded-Proto` (chained proxies send a
list such as `https, http`), trimmed and lowercased, when that entry is `http`
or `https`; any other value, or none, falls back to whether the request arrived
over TLS. The server-agent config download (`server-agent.json`) derives its
fallback `gateway_url` with the same function. The mesh URL is never put
into the file. The config, list and manifest responses carry
`Cache-Control: no-store`; a connect manifest that exists but does not parse is
logged as a warning and listed as no binaries.

**Download flow and macOS Gatekeeper.** Browsers set `com.apple.quarantine`, and
Gatekeeper rejects a binary that is not Developer-ID-signed and notarised
(Go's automatic ad-hoc signature does not count). `curl` sets no quarantine
attribute, so the portal leads with the terminal command on macOS and keeps the
browser button secondary. The command never contains a token: the POSIX form
reads it hidden (`stty -echo; read -r`, portable between bash and zsh) inside
a subshell and hands it to `curl -H @-` through the `printf` builtin, the
PowerShell form uses `Read-Host -AsSecureString`, so the token stays out of
the shell history and of every process's argv; without a gateway URL both
omit the config download. Neither form starts the program after a failed
download (it could be an older copy from an earlier run): the POSIX form chains
with `&&`, the PowerShell form runs as one script block `& { … }` that sets
`$ErrorActionPreference='Stop'`, so a failed `iwr` (401, 404, network) ends the
block before `.\gateway-connect.exe`. The script block is the subshell's
counterpart: it scopes the token variables and both preferences, so the user's
session keeps none of them (one pasteable line, Windows PowerShell 5.1 and 7).
A browser download of the program is saved as `gateway-connect`
(`gateway-connect.exe`), and the hint names that file with `chmod +x`
(browsers drop the execute bit), `xattr -d com.apple.quarantine` and
"Dennoch öffnen" in System Settings. The same ordering and hint apply to the
server-agent section, which names the file its download is saved as (the
manifest filename, e.g. `server-agent-darwin-arm64`). Windows SmartScreen
needs "Weitere Informationen → Trotzdem ausführen". The binaries are not
patched at download time (that would
break the ad-hoc signature and the manifest SHA-256), which is why the URL
travels in a separate file. See
[ADR-124](09-architecture-decisions.md#adr-124--gateway-connect-generic-binary--downloaded-url-config-no-code-signing).

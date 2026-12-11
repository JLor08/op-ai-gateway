# Configuration

How the OP AI Gateway backend and the ServerAgent resolve their settings — precedence, defaults, database driver selection, bootstrap seeding, and dev conveniences. For the exhaustive variable-by-variable listing, see [Configuration & Environment Variables (Reference)](../reference/config-env.md).

## 1. Configuration model

Both binaries are env-first: every setting has a built-in default, can be overridden by an environment variable, and (for the backend) can also be set through an optional JSON config file. The ServerAgent adds a fourth, highest-priority layer: command-line flags.

```mermaid
flowchart LR
    subgraph Backend["op-ai-gateway (internal/config)"]
        direction LR
        BE1[built-in default] --> BE2["config file<br/>(OP_AI_GATEWAY_CONFIG)"] --> BE3["env var<br/>OP_AI_GATEWAY_*"]
    end
    subgraph Agent["op-ai-server-agent (server-agent/internal/config)"]
        direction LR
        A1[built-in default] --> A2["config file<br/>(OP_AGENT_CONFIG)"] --> A3["env var<br/>OP_AGENT_*"] --> A4["CLI flag<br/>-gateway-url, -token, ..."]
    end
```

Highest priority wins; each stage only fills in what the stage before it left unset.

### Backend: `internal/config/config.go`

- `Load()` reads an optional JSON file, then resolves every field through a `getenv` shim that checks the real environment first and falls back to the file's value for the same key.
- The config file uses **the same keys as the env vars** (e.g. `{"OP_AI_GATEWAY_ADDR": "127.0.0.1:8080"}`), so any documented variable can be set in the file; an environment variable of the same name always wins.
- File path: `OP_AI_GATEWAY_CONFIG` if set, else `gateway.json` next to the binary. A missing *default* file is fine (silently ignored); an explicitly configured file that cannot be read, or malformed JSON (including trailing content after the JSON object), is a **fatal startup error**.
- Values in the file may be JSON strings, booleans, or numbers — all are coerced to the string form the env-var loader expects.
- Typed parsing helpers apply per-field semantics: `boolean` accepts `1/true/yes/on`; `integer` falls back to the default on empty/unparseable/`<= 0`; `integerFloor` additionally clamps a too-small positive value up to a floor (protects against a misconfigured value hammering an external API); `integerAllowZero` treats an explicit `0` as a valid "off" value; `duration` parses a Go duration string; `floatRatio` clamps into `[0,1]`.

### ServerAgent: `server-agent/internal/config/config.go`

- `Load(args, getenv)` takes injected arguments and an env lookup function (never touches `os.Args`/`os.Getenv` directly), so precedence is explicit and testable: **flag (if explicitly passed) > environment variable > config file > built-in default.**
- File path: `-config` flag, else `OP_AGENT_CONFIG`, else `server-agent.json` next to the binary. Same fatal-vs-silent-missing rule as the backend.
- The JSON file supports whole-line `//` comments (a `//` inside a value such as an `https://` URL is left alone) — the portal's "download agent config" flow generates an annotated file.
- Flag defaults are all empty/zero, and `fs.Visit` distinguishes "flag explicitly passed" from "flag left at its zero value" — this also keeps the bearer token out of `-h` usage text (a non-empty flag default would otherwise leak it).
- Two path-valued settings (`ca-file`, `ca-cache-file`) are resolved relative to the **selected config file's directory** if given as a relative path, so a generated config bundle is portable regardless of the process's working directory.
- `Validate()` enforces the required fields (`gateway_url`, `token`, both non-empty; `gateway_url` must be an absolute `http(s)://host` URL) and the enumerated fields (`transport`, `cert_mode`, `cert_proxy_routes_mode`) before `Load` returns.

## 2. Sensible defaults

Both binaries are designed to start with **zero configuration** for local/dev use. Key backend defaults (see the [reference](../reference/config-env.md) for the complete list):

| Setting | Default |
|---|---|
| `OP_AI_GATEWAY_ADDR` | `127.0.0.1:8080` |
| `OP_AI_GATEWAY_PUBLIC_URL` | `http://localhost:8080` |
| `OP_AI_GATEWAY_DB_DRIVER` | `memory` |
| `OP_AI_GATEWAY_DEFAULT_LANGUAGE` | `de` |
| `OP_AI_GATEWAY_LOG_LEVEL` | `info` |
| `OP_AI_GATEWAY_AUTO_MIGRATE` | `true` |
| `OP_AI_GATEWAY_SESSION_COOKIE_SECURE` | unset → auto (see §6) |

The agent's most important default is its collection `interval` (1s, floor 250ms) and its telemetry `transport`, which resolves to **`websocket`** when nothing else sets it (the flag/env/file default is empty and `Load` fills in `TransportWebSocket` after resolution — not `post`, despite an older doc comment in the source suggesting otherwise).

## 3. Database driver selection

`OP_AI_GATEWAY_DB_DRIVER` selects one of three storage backends behind a single `internal/store` dialect seam (`cmd/gateway/main.go`, `buildGatewayServer`):

| Driver | Value | Persistence | Typical use |
|---|---|---|---|
| Memory | `memory` (default, or empty) | None — volatile, gone on process exit | Local development, quick demos, CI |
| SQLite | `sqlite` | Single file (`OP_AI_GATEWAY_SQLITE_PATH`) | Single-node bundled deployment |
| PostgreSQL | `postgres` | External Postgres (`OP_AI_GATEWAY_POSTGRES_DSN`) | Deployment on an external database, one gateway process per store (below) |

One gateway process per store is assumed, PostgreSQL included: a benchmark run's server reservation lives only in the process that runs it, so another gateway process on the same store routes requests to that server and, when it starts, settles the run's override lease as a leftover ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks), [Agent-Managed Model Runtime §11.10](agent-runtime-manager.md#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)).

An unrecognized driver value is a fatal startup error. SQLite and PostgreSQL run the **same forward-only migration set** through the dialect seam; `OP_AI_GATEWAY_AUTO_MIGRATE` (default `true`) applies any pending migrations transactionally at startup. The memory driver has no migrations — its schema is whatever the in-process seed code builds.

## 4. Bootstrap admin & token seeding

For the two persistent drivers (SQLite, PostgreSQL), an operator seeds the first administrator through environment variables rather than an interactive setup step (`cmd/gateway/main.go`, `bootstrapAdmin` — shared by both drivers via the common store interface):

- `OP_AI_GATEWAY_BOOTSTRAP_ADMIN_EMAIL` and `OP_AI_GATEWAY_BOOTSTRAP_API_TOKEN` must be set **together**; setting only one is a fatal startup error.
- This creates (idempotently, fixed IDs `usr_bootstrap_admin` / `tok_bootstrap_admin`) a `system_admin` user and an API token scoped `["gateway:use","admin"]`. Re-running with the same values on an existing install is a no-op (a conflicting existing token secret, or a different owning user, is a startup error).
- `OP_AI_GATEWAY_BOOTSTRAP_ADMIN_NAME` defaults to the email address when unset.
- `OP_AI_GATEWAY_BOOTSTRAP_ADMIN_PASSWORD` is optional and additive: if set, it seeds a **login-able** admin directly (useful for fully automated/container deploys); if the admin already exists without a password, a later redeploy that supplies this variable adopts it — an already-set password is never overwritten.
- If no bootstrap password is supplied, the gateway logs a one-time invite link (`<public_url>/set-password?token=...`) at startup instead, mirroring the normal invite-email flow.

The memory driver does **not** use any `BOOTSTRAP_*` variable — see §5.

## 5. Memory-mode dev conveniences

When `OP_AI_GATEWAY_DB_DRIVER` is `memory` (the default), `cmd/gateway/main.go`'s `memoryDeps` seeds a ready-to-use environment automatically:

| Seeded item | Identity | Controlling variable | Default |
|---|---|---|---|
| Dev user | `usr_dev` / `dev@example.test`, role `system_admin` | `OP_AI_GATEWAY_DEV_PASSWORD` | `dev-secret` |
| Dev API token | `tok_dev`, scopes `["gateway:use","admin"]` | `OP_AI_GATEWAY_DEV_TOKEN` | `dev-secret` |
| Dev agent secret | seeds a mock AI server's agent token | `OP_AI_GATEWAY_DEV_AGENT_TOKEN` | `dev-agent-secret` |
| Mock AI server + model mappings | `seedDefaultServer` | — | always seeded when the driver has no servers yet |

These three `DEV_*` variables are read directly via `os.Getenv` in `cmd/gateway/main.go` (they are **not** fields of `config.Config` and do not appear in the JSON config file schema). Their `dev-secret`/`dev-agent-secret` defaults only apply when `OP_AI_GATEWAY_ADDR` binds to a loopback address; binding to any non-loopback address without an explicit value is a **fatal startup error** — the gateway refuses to run a guessable credential on a reachable interface.

`seedDefaultServer` also runs for SQLite/PostgreSQL when the driver has no `ai_servers` rows yet (`seedDefaultServerIfEmpty`), so a fresh persistent install gets the same mock server + mappings to route against out of the box; it is skipped once any real server exists.

## 6. Sessions, cookies, and the agent's own auth

The session cookie (`op_ai_gateway_session`) is `HttpOnly` and its `Secure` flag is controlled by `OP_AI_GATEWAY_SESSION_COOKIE_SECURE`: an explicit `true/false` (accepting the same truthy/falsy strings as other booleans) wins; when unset, it is derived automatically as `!isLoopbackAddr(OP_AI_GATEWAY_ADDR)` — secure by default on any non-loopback bind, relaxed for local HTTP development. `OP_AI_GATEWAY_SESSION_IDLE_TTL` / `OP_AI_GATEWAY_SESSION_MAX_TTL` bound session lifetime; `OP_AI_GATEWAY_SYSTEM_ADMIN_MODE_TTL_SECONDS` bounds the System-Admin step-up elevation window. See [HTTP API Surface](../reference/api-surface.md) for how the cookie, the `X-OP-CSRF` header, and bearer tokens combine into the auth model, and the security/auth chapter for RBAC and step-up details.

## 7. Configuring the ServerAgent

The ServerAgent (`op-ai-server-agent`, one process per monitored AI server) is configured via `OP_AGENT_*` env vars, an optional JSON file, and CLI flags (§1). Required fields: `gateway_url` (absolute `http://`/`https://` URL) and `token` (the per-server agent bearer token, minted by the portal). Everything else is optional:

- **Transport** (`transport` / `OP_AGENT_TRANSPORT`): `post` (one HTTP POST per telemetry sample) or `websocket` (one persistent connection, the effective default — see §2).
- **Storage and install directories** (`storage_binaries_dir`, `storage_models_dir`, `install_binaries_dir`, `install_models_dir` / `OP_AGENT_STORAGE_BINARIES_DIR` and siblings): optional absolute paths, file and environment only (no flag form). A `storage_*` one switches on the agent's storage role and an `install_*` one its copy-target role ([Storage Servers §4](storage-servers.md#4-agent-directories), [§16](storage-servers.md#16-copy-jobs)); all four drive the disk telemetry. A storage directory and an install directory must not be equal or nested in each other (startup error). `storage_max_concurrent_transfers` also caps the copies a target pulls at once. With an install directory set the agent keeps its install ledger beside the runtime cache (`server-agent-install-ledger.json`, not configurable); a `runtime_cache` that would put it inside an install or storage directory, or a relative one, is a startup error ([Storage Servers §17](storage-servers.md#17-the-install-ledger)).
- **Storage-role settings** (six keys, file and environment only, no flag form): `storage_listen` / `OP_AGENT_STORAGE_LISTEN` (bind host, resolved once at start), `storage_listen_port` / `OP_AGENT_STORAGE_LISTEN_PORT` (default `8700`), `storage_hf_token_env` / `OP_AGENT_STORAGE_HF_TOKEN_ENV` (the name of the variable that holds the Hugging Face token, never the token), `storage_hf_endpoint` / `OP_AGENT_STORAGE_HF_ENDPOINT` (default `https://huggingface.co`), `storage_max_concurrent_transfers` / `OP_AGENT_STORAGE_MAX_CONCURRENT_TRANSFERS` (`1`..`16`, default `2`) and `storage_max_transfer_mbps` / `OP_AGENT_STORAGE_MAX_TRANSFER_MBPS` (`0` = unlimited; serves copies only, not uploads or imports). The agent also caches the last transfer document beside the runtime cache (`server-agent-transfers.cache.json`); with an `agent_key` the copy secrets in it are sealed (`op-ai-gateway/transfer-cache/v1`).
- **Install packages** (agent 0.29.0, four keys, file and environment only, no flag form): `install_allow_scripts` / `OP_AGENT_INSTALL_ALLOW_SCRIPTS` (default `false`) lets a binary package's `sh` install script run at its final path (never as uid 0, never natively on Windows); `install_script_timeout` / `OP_AGENT_INSTALL_SCRIPT_TIMEOUT` (default `2h`, `1m`..`24h`) bounds one run; `install_wsl_roots` / `OP_AGENT_INSTALL_WSL_ROOTS` names one install root per WSL distro (`wsl://<distro>/<path>`) and `install_wsl_helpers` / `OP_AGENT_INSTALL_WSL_HELPERS` the install helper (the agent's static Linux build) inside each such distro. A WSL root needs `runtime_wsl_exe`, a non-root `runtime_wsl_user`, a native install directory (WSL copies stage natively) and a helper for its distro, and every helper needs a root; anything else is a startup error. A script is trusted as far as the account it runs as, and the gateway can set none of these ([Storage Servers §20](storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots), [ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)).
- **Storage mirror** (agent 0.30.0, six keys, file and environment only, no flag form): `mirror_dir` / `OP_AGENT_MIRROR_DIR` (the mirror store on a storage server; set, it serves the mirror and declares `mirror_serve`; it needs a storage directory and must not overlap a storage or install directory), `mirror_allow_internet` / `OP_AGENT_MIRROR_ALLOW_INTERNET` (default `false`, the local hard switch for upstream fetches: effective internet needs it **and** the portal's setting), `mirror_max_bytes` / `OP_AGENT_MIRROR_MAX_BYTES` (a local cap, `0` = none; the smaller of it and the portal's cap applies), `mirror_tool_uv` / `OP_AGENT_MIRROR_TOOL_UV` (the absolute `uv` path for pypi prefill), `mirror_client` / `OP_AGENT_MIRROR_CLIENT` (default `false`, the local opt-in for the forwarder and the client configuration on an AI server, declared as `mirror_client`) and `mirror_client_port` / `OP_AGENT_MIRROR_CLIENT_PORT` (default `7480`, `1024`..`65535`). The gateway can turn neither switch on. The mirror's read key and peer key arrive in the transfer document and are sealed in the agent's transfer cache like the copy secrets; the system-wide pip and uv files (and the `/etc/environment` block for Hugging Face) are written only by the manual `mirror-setup` subcommand ([Storage Mirror](storage-mirror.md#2-local-hard-switches), [§8](storage-mirror.md#8-system-setup-mirror-setup)). Agent 0.31.0 (the `huggingface` and `files` source types and the cache browser) adds **no setting**: the new types need no tool, and what changes for the AI server's children is the mirror environment the agent derives from the profile, `OP_MIRROR_HUGGINGFACE_URL`, `OP_MIRROR_FILES_URL`, `HF_ENDPOINT` and `HF_HUB_DISABLE_XET=1` beside the pypi names ([Storage Mirror §6](storage-mirror.md#6-client-configuration)). Agent 0.32.0 (the `apt` and `oci` source types) adds two, file and environment only: `mirror_tool_apt_get` / `OP_AGENT_MIRROR_TOOL_APT_GET` (the absolute `apt-get` path for apt prefill; it counts only on a Debian-family storage server, empty means apt entries fail with `mirror.prefill_tool_missing`) and `mirror_client_oci_base_port` / `OP_AGENT_MIRROR_CLIENT_OCI_BASE_PORT` (default `7481`, `1024`..`65535`: an oci source of the profile listens on this port plus its gateway-assigned offset; a source whose port cannot be used is reported down with `mirror.port_unavailable`, not refused at startup). apt and oci set no environment for children; `mirror-setup` points apt (`/etc/apt/sources.list.d/op-ai-mirror.sources`) and the Docker daemon (`/etc/docker/daemon.json`) at the forwarder ([Storage Mirror §8](storage-mirror.md#8-system-setup-mirror-setup)).
- **Certificate mode** (`cert_mode` / `OP_AGENT_CERT_MODE`): `off` (default — never contacts the certificate endpoint), `files` (writes the mesh leaf certificate to `cert_dir` and runs `cert_reload_command` on a real change), or `proxy` (does everything `files` does, and additionally runs the agent-side TLS-terminating reverse proxy described in `server-agent/internal/proxy`). `cert_dir` is required unless the mode is `off`. `cert_reload_command` is a **local-only** shell command — it can never be delivered by the gateway, only configured on the agent's own file/env/flag.
- **Certificate poll cadence** (`cert_poll_interval` / `OP_AGENT_CERT_POLL_INTERVAL`): unset or `0` means *automatic* (the concrete cadence is derived from `transport`); an explicit positive value below the one-minute floor is clamped up rather than honored, because polling a certificate/key-serving endpoint too fast is a self-inflicted denial of service.
- **Proxy routes** (`cert_proxy_routes`, `cert_proxy_routes_mode`): configuration-file-only settings (no env-var form) that seed local TLS proxy routes used when `cert_mode` is `proxy`. `cert_proxy_routes_mode` is `fallback` (default — a local route only fills a listen port the gateway did not provide) or `override` (a local route wins over a gateway-provided one on the same listen port).
- **Telemetry sourcing**: `metrics_url` (optional inference `/metrics` scrape), `model_status_url` + `model_status_format` (poll a loaded-models endpoint in `openai`/`llama_swap`/`llama_cpp`/`litellm`/auto form), `lhm_url` (optional LibreHardwareMonitor `/data.json` URL for Windows CPU/system power), `powercap_root` (optional powercap root for the RAPL collector, e.g. a Proxmox hostpower virtiofs mount or, on Windows, its drive root), `hostpower_url` (optional hostpower HTTP endpoint on the Proxmox host), `hostpower_token` (optional per-VM token for it; secret; empty means MAC mode), `hostpower_tls_fingerprint` (optional SHA-256 fingerprint of the hostpower endpoint's TLS certificate for an `https://` `hostpower_url`; not a secret, logged normalised at Debug; an invalid value or a pin with `http://` fails every hostpower request, with a startup warning; [ADR-118](../09-architecture-decisions.md#adr-118--hostpower-http-over-tls-13-with-a-self-signed-server-certificate-the-guest-pins-by-sha-256)) and `helper_socket` (the Unix socket of the root `server-agent helper` an unprivileged Linux agent reads RAPL counters and memory modules from; defaults to `/run/op-agent-helper/agent.sock` on Linux and to empty elsewhere, `off` disables it because an empty env var cannot, a non-absolute path or a value set off Linux is a startup warning and leaves the helper off; [ADR-117](../09-architecture-decisions.md#adr-117--a-root-only-agent-helper-serves-rapl-counters-and-dimms-over-a-peer-checked-unix-socket-so-the-linux-agent-runs-unprivileged)). The resolved `helper_socket` is logged with the other resolved settings at Debug.
- **TLS trust**: `ca_file` (operator-managed PEM the agent only reads), `ca_cache_file` (agent-managed cache written atomically), `ca_pem` (inline bootstrap CA from a generated config), `tls_insecure` (skip verification — development only).
- **Managed model runtime** (`runtime_source`, `runtime_config`, `runtime_allowed_binaries`, `runtime_allowed_dirs`, `runtime_allowed_log_dirs`, `runtime_allow_installed_binaries`, `runtime_cache`, `config_files_dir`, `runtime_router_bind`): whether launch specifications come from the gateway or a local file, and the agent-operator boundary on what may actually execute. Both allowlists also take `wsl://<distro>/<Linux path>` entries for binaries and directories inside a WSL2 distro ([Agent-Managed Model Runtime §3.8](agent-runtime-manager.md#38-execution-modes-wsl2), [ADR-102](../09-architecture-decisions.md#adr-102--one-runtime-allowlist-with-wsl-entries-the-binary-inventory-and-picker-see-wsl-binaries)). One of these has an *empty* value that is load-bearing rather than merely unset — an empty binary allowlist starts nothing. A non-empty directory allowlist confines any spec that sets a `work_dir` to the permitted subtrees; a spec that sets none runs beside its binary and is permitted regardless. `runtime_allowed_log_dirs` names the directories, besides a spec's own `${CONFIG_DIR}`, from which the agent may tail the log files a spec declares; empty means only `${CONFIG_DIR}` ([§3.1.3](agent-runtime-manager.md#313-runtime_allowed_log_dirs-which-files-the-agent-may-read)). `config_files_dir` / `OP_AGENT_CONFIG_FILES_DIR` (flag `-config-files-dir`, default `server-agent-config-files` beside the binary, a relative file value resolved beside the config file) is the agent-owned base directory under which the agent writes the config files a spec asks for, one `<spec-id>/` subdirectory each — never the spec's `work_dir`, and never chosen by the gateway, which supplies only a file's name and content ([§3.5](agent-runtime-manager.md#35-config-files-the-agent-writes-before-it-launches-the-child)). `runtime_allow_installed_binaries` / `OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES` (bool, file and environment only, no flag form, default `false`) is the opt-in that lets a binary the agent installed through a verified copy job start without an allowlist entry, bound to the install ledger's hashes of its whole package (or the snapshot of a package built by an install script) and verified off the runtime loop before a start, limited to a package's declared entry points when its archive carries `op-package.json`; it needs `install_binaries_dir`, and the gateway can never set it ([§3.1.4](agent-runtime-manager.md#314-runtime_allow_installed_binaries-installed-binaries-under-the-local-opt-in), [Storage Servers §18](storage-servers.md#18-installed-binaries-the-local-opt-in)). See [Agent-Managed Model Runtime §3 and §14](agent-runtime-manager.md).
- **Resource accounting** (`OP_AGENT_VRAM_HEADROOM_MB`, `OP_AGENT_HOST_RAM_RESERVE_MB`, `OP_AGENT_RAM_BOOTSTRAP_GUESS_MB`): three **env-only** integers (megabytes; no flag and no config-file key, so they resolve env > default) that tune the admission budgets the agent now derives by default: the headroom held back from each auto-detected per-GPU VRAM budget (default `0`), the host RAM held back from the host-RAM pool (default `2048`), and the conservative RAM charged to a spec of unknown RAM demand on its first start (default `4096`, `0` = off). A negative or malformed value falls back to the default rather than failing the load. They are operator-only: the gateway can never supply them ([ADR-083](../09-architecture-decisions.md#adr-083--resource-accounting-is-on-by-default-vram-budgets-auto-detect-from-device-totals-and-an-operator-budget-overrides), [ADR-085](../09-architecture-decisions.md#adr-085--ram-is-a-co-equal-host-scoped-admission-axis-one-host-wide-pool-on-live-available-memory), [ADR-086](../09-architecture-decisions.md#adr-086--cold-start-bootstrap-measure-first-safely-with-a-guarded-ram-start-a-one-shot-vram-eviction-and-a-bounded-failure-path)).
- **Eviction grace** (`OP_AGENT_EVICTION_GRACE_SECONDS`): a fourth **env-only** integer (seconds; no flag and no config-file key) for how long after a managed model was last used the agent will not evict it to make room for another start (default `30`, `0` = off, at most `86400`; a negative, fractional, malformed or larger value falls back to the default rather than failing the load). A start that could only be made room for by evicting a protected model waits instead and is woken when the window expires. It is operator-only like the settings above: the gateway never supplies it, and what *is* evictable is chosen same-role first from the role the gateway pushes ([ADR-089](../09-architecture-decisions.md#adr-089--eviction-is-role-aware-and-grace-protected-and-co-residency-rides-the-unchanged-wire-list-so-an-older-agent-stays-correct), [Agent-Managed Model Runtime §5.4](agent-runtime-manager.md#54-eviction-queueing-and-drain)).

- **llama.cpp RPC clusters add no setting on either binary**
  ([ADR-096](../09-architecture-decisions.md#adr-096--llamacpp-rpc-cluster-mode-the-gateway-starts-members-first-and-stays-off-the-data-path-transport-and-network-are-chosen-per-cluster)).
  A cluster is configured in the portal and stored with the head's launch spec
  and the servers involved (member mode, network, transport, members; each
  server's `lan_address`, `lan_bind_only`, RPC membership and consent). On the
  agent, the existing settings decide what a cluster may do there: the binary
  allowlist must name the `llama-server` (head) or `ggml-rpc-server` (member) of
  the build the cluster uses, and is what the agent's binary inventory reports;
  a member's tensor cache lives under `config_files_dir` (`rpc/<head spec id>/`).
  The one cluster value the gateway keeps in its system settings,
  `netbird_default_policy_state`, is written by the NetBird policy pass and is
  not operator input ([Networking & Mesh §12](networking-mesh.md#12-rpc-cluster-policies-op-gw-rpc)).

See [Configuration & Environment Variables (Reference)](../reference/config-env.md) for the full `OP_AGENT_*` table with every default and floor/clamp rule.

That reference **opens by claiming an exhaustive listing** of every environment
variable, which makes adding the row a required part of adding a setting — in the
same branch as the behaviour, per the repository's documentation rule. Its agent
section additionally asserts that every row has a matching CLI flag and JSON
config-file key with precedence flag > env > file > default, and that claim
carries exceptions, which that section's own introduction enumerates (and
`scripts/check-docs.sh` gates the flag half of) rather than a count kept here. For
example, `OP_AGENT_RUNTIME_ALLOWED_BINARIES`, `OP_AGENT_RUNTIME_ALLOWED_DIRS` and
`OP_AGENT_RUNTIME_ALLOWED_LOG_DIRS` are list-valued with **no flag form** (env, comma-separated, > file > default),
`OP_AGENT_CONFIG` has a flag (`-config`) but **no config-file key** — necessarily,
since it names the file to read — and the four env-only settings (the three
resource-accounting knobs and `OP_AGENT_EVICTION_GRACE_SECONDS`) have neither. An unqualified exhaustiveness or
parity claim silently becomes false with the next setting; stating that the claim
is load-bearing is what keeps it true.

## 8. The generated ServerAgent config document, and how its copies stay honest

The portal offers a ready-made annotated JSONC config for a new agent — the
easiest way to start one, and for most operators the *only* documentation they
read before the agent runs. That single document is produced or consumed by four
independent pieces of code, in two languages and two Go modules, none of which
can import another:

| Copy | Role |
|---|---|
| `internal/gateway/agent_binaries.go` (`buildAgentConfigJSON`) | Produces it, behind the `curl` endpoint. |
| `gateway/frontend/src/components/AgentTokenSection.tsx` (`buildServerAgentConfig`) | Produces it, behind the portal's **download button**. |
| `server-agent/internal/config/config.go` (`fileConfig`) | Defines what the agent will actually read. |
| `server-agent/README.md` | Documents the same keys for the operator. |

Every generated document carries a fresh **`agent_key`**: 32 random bytes as 64
hex characters, minted per download (`newAgentConfigKey` on the gateway,
`crypto.getRandomValues` in the portal). It is deliberately not part of the
shared config material (`agentConfigMaterial`), which stays identical between the
token responses and the direct download. The key is a host-local secret: the
gateway does not store or log it, and the agent derives per-purpose subkeys from
it (`internal/agentkey`; env `OP_AGENT_AGENT_KEY`, no flag).

One checked-in golden, **`server-agent/testdata/server-agent.config.jsonc`**,
now joins them. It lives in the `server-agent` module because that module owns
the file format, and four checks hang off it:

- both **producers** must equal it byte for byte —
  `TestBuildAgentConfigJSONMatchesSharedGolden` on the Go side (which also
  regenerates it, behind an explicit `-update-agent-config-golden` flag) and the
  golden test in `AgentTokenSection.test.tsx` on the portal side. This is the
  only thing that compares the two copies **to each other**;
- its key set must match every `json` tag on `fileConfig`, **by reflection** — so
  a setting the agent can read fails the moment it exists without the template
  mentioning it, and a template key the agent would silently ignore fails too;
- it must **load** through the real `config.Load` to the documented default for
  every field, which is the only proof that a JSONC document the gateway
  generates actually parses and resolves in the agent;
- every key must appear in `server-agent/README.md`, which is what stops the
  operator-facing reference from falling behind the file it describes.

No hand-maintained key list survives in that chain. The previous arrangement had
one per producer and nothing between them, so the copies could disagree
indefinitely — and did. The generated template shipped **one** of the six
`runtime_*` settings, `runtime_router_bind`, while its comment referred the
operator to the README for the other five; it omitted `cert_proxy_routes` and
`cert_proxy_routes_mode` entirely; and it described `cert_mode: "proxy"` as not
yet implemented, which it has not been true of since the agent-side proxy
landed. The reflection and README checks found the last three of those the same
way they will find the next one.

The selection was the worst available. `runtime_router_bind` loads into a plain
string, so its absence and its empty value are indistinguishable — omitting it
was harmless. `runtime_allowed_binaries` is the opposite: an empty binary
allowlist is a deliberate **hard refusal**, so an operator filling in URL and
token from a runtime-aware-looking file got an agent that could not start
anything, with nothing in the file hinting that a setting was missing.

Which is why a generated template documents each key's **empty** value, not just
its meaning. Those semantics differ per key by design and cannot be conveyed by
the values, which must stay at their defaults in a document that cannot guess an
operator's paths: an empty `runtime_allowed_binaries` starts nothing, while an
empty `runtime_allowed_dirs` accepts *any* `work_dir` (an operator who does not
care should not have to enumerate a filesystem), an empty `runtime_allowed_log_dirs`
lets the agent tail only a spec's own `${CONFIG_DIR}`, and an empty `runtime_cache`
or `config_files_dir` each still resolves to a real default beside the binary. It is also this template's
empty `cert_dir` — not its `cert_mode: "off"`, which the derivation never reads
— that makes the runtime router's all-interfaces fallback the shipped default
(see [Agent-Managed Model Runtime §4.6](agent-runtime-manager.md)).

## See also

- [Configuration & Environment Variables (Reference)](../reference/config-env.md) — exhaustive variable tables.
- [HTTP API Surface (Reference)](../reference/api-surface.md) — how auth (session/CSRF/bearer/agent-token) is wired to each route group.
- [Agent-Managed Model Runtime](agent-runtime-manager.md) — the `runtime_*` agent settings in context, and the two configuration *sources* (gateway document vs local file) they select between.

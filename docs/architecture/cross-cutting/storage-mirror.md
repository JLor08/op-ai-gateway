# Storage Mirror: Pull-Through Package Cache, Forwarder, Prefill and System Setup

A storage server with a mirror directory also serves **package indexes** to the AI servers: a
pull-through cache inside the storage agent that fetches from the upstream index on a miss
(while it may go online), verifies every file against the hash the index publishes, keeps it,
and serves it from then on also when the internet is gone. AI servers reach it through a
**forwarder** of their own agent on `127.0.0.1`, so `pip`, `uv`, install scripts and runtime
children use the mirror without knowing where the storage servers are; the agent writes the
user-level pip and uv configuration for it, and a one-time `sudo` command (`mirror-setup`)
points the system-wide tools at it. An administrator defines **sources** (an upstream index of
a source type) and **profiles** (the sources an AI server uses, their order and a prefill list);
a **prefill run** resolves the list once and fills every storage server serving the profile's
sources, so an AI server can install offline what was prefetched for it.

Phase 1 ships the `pypi` source type only ([§14](#14-phase-1-limits)). The storage server, its
listener, roles, rights and the transfer document are described in
[Storage Servers](storage-servers.md); this chapter builds on them.

Decision record: [ADR-140](../09-architecture-decisions.md#adr-140--the-storage-mirror-is-a-pull-through-cache-inside-the-storage-agent-reached-through-a-local-forwarder-with-per-ai-server-read-keys-source-types-are-agent-adapters-system-setup-is-a-one-time-manual-sudo-command)
(the storage mirror is a pull-through cache inside the storage agent, reached through a local
forwarder with per-AI-server read keys; source types are agent adapters; system setup is a
one-time manual `sudo` command). It builds on
[ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)
(desired-state documents, results reported upward) and
[ADR-136](../09-architecture-decisions.md#adr-136--storage-copy-reachability-is-a-gateway-managed-netbird-family-with-a-24-h-linger)
(a gateway-managed NetBird family per storage server).

## Intent, guarantees and the approaches taken

AI servers in an isolated network cannot reach pypi.org, and an engine install (a vLLM or
SGLang virtual environment, [Storage Servers §20](storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots))
downloads hundreds of wheels. The mirror moves those downloads to the storage servers, which
may go online (or may have been filled while online), and makes them complete and verifiable.

The design treats these as failures even if everything else works:

- a file reaching a client whose published hash was not checked, or whose index publishes none;
- signed metadata changed on its way to a client, or a rewritten unsigned page that lost a hash;
- the storage server acting as an **open proxy**: fetching from a host that is neither the
  source's base host nor one of its listed redirect hosts, or for anyone without a key;
- the gateway alone making a storage server go online, or making an AI server run a forwarder
  or write configuration (both need a local opt-in, [§2](#2-local-hard-switches));
- a mirror read key reaching a program on the AI server;
- the gateway writing system files on an AI server.

| Question | Chosen | Rejected, and why |
|---|---|---|
| Where the cache lives | **Inside the storage agent**, on its existing listener and in a directory of its own ([§3](#3-the-storage-side)) | A separate proxy product per type (devpi, apt-cacher, a registry): one deployment, one auth model and one telemetry per type; a cache in the gateway: the gateway is not on the data path |
| How AI servers reach it | **A local forwarder** of the AI server's agent on `127.0.0.1` ([§5](#5-the-forwarder)): one fixed URL for every program, failover across storage servers, and the key stays in the agent | Programs talking to the storage servers directly: every config would carry a key and a host list, and failover would be each tool's own |
| Who may read | **A per-AI-server read key** scoped to its profile's sources ([§4](#4-keys-and-scopes)) | No auth on the mesh: anyone on the network would use the storage server as a download proxy |
| How source types are added | **Agent adapters** that describe themselves (fields, presets, target fields) in the capability report ([§3.2](#32-source-types-and-the-pypi-adapter)); the gateway validates against the reported descriptor | Types hard-coded in the gateway: every new type would need a gateway release in step with the agents |
| How system tools are pointed at it | **A one-time manual `sudo` command** that the portal prints ([§8](#8-system-setup-mirror-setup)) | The agent writing `/etc`: the agent must not run as root ([ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)); a privileged helper doing it on the gateway's word: the gateway would then write system files |
| How work reaches agents | **Sections of the existing transfer document** and parts of its report ([§11](#11-documents-reports-and-budgets)) | A second document and frame: a second delivery and acknowledgement path for the same agents |

The whole feature ships behind feature flags ([§11](#11-documents-reports-and-budgets)): an
agent that does not declare them is delivered nothing, and the portal hides what it cannot do.

## 1. Components

- **Gateway** (`portal/service_mirror*.go`): sources, profiles, per-storage-server settings,
  per-AI-server assignment and keys, prefill runs, fills and cache deletes, the documents, the
  NetBird family `op-gw-mirror-<storage server id>`. Persisted by migration 133
  ([data model](../reference/data-model.md#storage-mirror)).
- **Storage agent** (`server-agent/internal/mirror/...`): the store, the upstream fetcher, the
  adapters, the `/v1/mirror/` routes on the storage listener, the prefill runner, fills and cache
  deletes. Active while `mirror_dir` is set; it then declares `mirror_serve`.
- **AI server agent** (`server-agent/internal/mirror/forward`, `.../clientcfg`): the forwarder,
  the user-level pip and uv files, the environment for install scripts and runtime children, the
  WSL distros' files through the install helper. Active while `mirror_client` is on; it then
  declares `mirror_client`.
- **`mirror-setup`**, a subcommand of the agent binary that an operator runs once with `sudo`
  on a Linux AI server ([§8](#8-system-setup-mirror-setup)).
- **Portal**: the Mirror area (sources, profiles, prefill runs), the mirror settings of a storage
  server and the mirror status of an AI server ([§12](#12-rights-and-the-portal)).

## 2. Local hard switches

Two agent settings are local opt-ins that nothing the gateway sends can turn on
([config-env](../reference/config-env.md#agent-op_agent_)):

- **`mirror_allow_internet`** (default `false`) on the storage server. The mirror's
  **effective internet** is the gateway's `internet` setting for the server **and** this
  switch. Off, the mirror serves only what its store holds and answers a miss with the index's
  own `404` plus `X-OP-Mirror: miss-offline`; it never contacts an upstream. The portal shows
  both values and the effective one.
- **`mirror_client`** (default `false`) on the AI server. Off, there is no forwarder, no file
  is written, no environment is set, and the agent does not declare `mirror_client`, so the
  gateway sends it no mirror section. An agent started with it off **removes what an earlier
  client wrote**, by the marker rule of [§6](#6-client-configuration) (a user's file stays): the
  native `pip.conf` and `uv.toml` at once, and in each WSL distro whose helper lists
  `mirror_config` one `mirror-config {"remove":true}`, at the first minute's pass the distro
  runs (a stopped distro is never started); the pass ends when every distro was handled.

`mirror_dir` (the store; it needs a storage directory and must not overlap a storage or install
directory) is what makes a storage server a mirror server at all. The other settings are
`mirror_max_bytes` (a local size cap; the smaller of it and the portal's cap applies, `0` means
none), `mirror_tool_uv` (the absolute `uv` path prefill uses) and `mirror_client_port` (the
forwarder's port, default `7480`, `1024`..`65535`).

## 3. The storage side

### 3.1 Routes and authorization

The storage listener ([Storage Servers §9](storage-servers.md#9-the-storage-listener)) serves
`GET` and `HEAD /v1/mirror/{source}/{path...}`; any other method is `405`. Each request carries
`Authorization: Bearer <key>`. The checks run in this order:

1. no key, or a key whose SHA-256 matches no grant (compared in constant time against every
   grant): `401 mirror.unauthorized` with `WWW-Authenticate: Bearer`;
2. a source the server does not serve: `404 mirror.source_unknown`;
3. a key whose scope does not include the source: `403 mirror.source_forbidden`.

The source's adapter then answers. A `storage` key that sends `X-OP-Mirror-Origin: prefill`
records what it fetches as prefill ([§3.4](#34-store-and-retention)); any other read is
on-demand.

### 3.2 Source types and the pypi adapter

A source type is an **adapter** in the agent. Each reports a descriptor in the storage agent's
`mirror` capability block: `type`, `adapter_version`, the prefill `tool`, its `config_fields`,
`target_fields` and `presets`. The gateway's type list (`GET /api/portal/mirror/types`) is the
union over the storage servers, the highest `adapter_version` per type, and a source's config is
validated against it; a stored source whose config no longer validates is not served.

The `pypi` adapter (adapter version 1, tool `uv`, base URL field `index_url`) serves the PEP 503
and PEP 691 simple API below `/<source>/`:

| Route | Behaviour |
|---|---|
| `simple/` | The index root, stored as fetched; fresh for 1 h |
| `simple/<project>/` | A project page (JSON preferred upstream, HTML accepted), every file link rewritten page-relative to `../../files/<project>/<host>/<path>` with its hash fragment and every other field kept; fresh for 10 min. A page stored as JSON is answered as JSON only to a client whose `Accept` asks for `application/vnd.pypi.simple.v1+json` or `…latest+json`; any other client (an older pip) gets a PEP 503 HTML page rendered from it (hash fragment, `data-requires-python`, `data-yanked`, `data-dist-info-metadata`/`data-core-metadata`). A page stored as HTML is served as stored. The answer carries `Vary: Accept` |
| `files/<project>/<host>/<path...>` | A file, verified against the sha256 the stored page publishes for it |
| `files/.../<file>.metadata` | The PEP 658 metadata file, verified against its own published hash |

A link to a host that is not allowed, or that is not `https`, is dropped from the page. Offline,
the last good copy of a page is served whatever its age. Presets: `pypi`
(`https://pypi.org/simple`, redirect host `files.pythonhosted.org`) and `pytorch-cu126`,
`pytorch-cu128`, `pytorch-cpu` (`https://download.pytorch.org/whl/<variant>`, redirect host
`download.pytorch.org`, variant group `pytorch`). A profile's target has `platform`
(`linux-x86_64` or `linux-aarch64`), `python_version` (`3.N`) and `manylinux` (`2_17` to `2_40`,
default `2_28`).

**Signed metadata is never rewritten.** An adapter passes signed metadata to the client byte
for byte; only unsigned pages are rewritten, and a rewrite keeps every hash. The pypi indexes
publish no signed metadata, so in phase 1 the rule applies to the index root (stored as fetched)
and the metadata files (served as published); the project pages are unsigned and rewritten.

### 3.3 The upstream fetcher: no open proxy

- Only `https`, through no proxy (`Proxy: nil`), TLS 1.2 or newer.
- **The host allowlist** is the source's base host plus its `redirect_hosts` (at most 16). At
  most 5 redirects, each to an allowed host; anything else is `502 mirror.host_not_allowed`.
  The fetcher never fetches a URL a client names: a client names a source and a path, and the
  adapter maps that to the source's own base URL.
- A source's `credential_env` names an environment variable of the storage agent; its value is
  read per request and sent as `Authorization` to the base host only, never to a redirect host.
  The gateway stores only the name, and shows it only to the storage server's managers. The name
  must start with **`OP_MIRROR_CRED_`**: the gateway chooses the variable and the base URL, so
  without a namespace a gateway administrator could make the agent send its own secrets
  (`OP_AGENT_*`) or the variable `storage_hf_token_env` names to a host of their choice. The
  gateway refuses any other name (`400 mirror.config_invalid`, naming the field), and the agent
  refuses it on its own: it sends no credential and logs one warning naming the variable, never
  a value.
- An idle timeout of 2 min, and metadata bodies capped at 256 MiB.

Adapter failures answer with a code:

| Failure | Answer |
|---|---|
| A redirect or file host outside the allowlist | `502 mirror.host_not_allowed` |
| The index publishes no hash for the file | `409 mirror.integrity_unknown` (never served) |
| Hash mismatch | `502 mirror.integrity_failed`, or the connection is aborted once bytes were sent |
| Quota reached under `keep` | `507 mirror.space_exhausted` |
| Upstream unreachable or `5xx` | `502 mirror.upstream_failed` |
| Anything else | `500 mirror.io_failed` |
| A miss while effective internet is off | the index's own `404` with `X-OP-Mirror: miss-offline` |

### 3.4 Store and retention

Content-addressed blobs (`blobs/sha256/<2 hex>/<hash>`) with a journal per source, every access
through `os.Root` below `mirror_dir`. A blob is renamed into place before its index record is
written, so a record never names a missing blob. Entries are **artifacts** (immutable files) or
**meta** (replaceable pages, never evicted), and record their origin: on-demand, prefill or sync.

Retention is per storage server: **`keep`** (the default) never evicts and fails a new file
with `mirror.space_exhausted` at the cap; **`lru`** evicts on-demand and sync entries first and
prefill entries last, each by last access. The cap is the smaller of the portal's `max_bytes`
and the local `mirror_max_bytes` (`0` means none); it applies to the stored blobs, each counted
once however many sources share it. The `mirror` capability block reports per source the
entries, bytes and prefill bytes (a blob two sources share counts in both), the store's total
**`used_bytes`** (each blob once, the figure the cap applies to), and **`space_exhausted`**: the
store refused a new file for lack of space (`mirror.space_exhausted`) and no room was made since
(a delete that freed bytes, a larger or removed cap, or under `lru` an eviction that made room
clears it; a smaller file that still fits without one does not). The volume is reported as disk
kind `storage_mirror`. The portal's storage mirror view shows
`used_bytes` against the effective cap ("Used X of cap") and, under `keep`, warns that the store
is full when the agent reports `space_exhausted` or `used_bytes` reached the cap.

### 3.5 Cache deletes

A storage server's manager can delete cached entries by source and path prefix
(`POST .../mirror/cache-deletes`, a prefix of at most 1024 bytes of printable UTF-8; an empty
prefix covers the whole source). The source must be a valid name but need not be served any more, so a
leftover cache of an unserved source stays deletable. The request is refused
(`400 mirror.config_invalid`) only when the agent is known to lack `mirror_serve` or the server
serves no source at all. The delete travels in the document; the agent reports the entries and
bytes removed. A pending delete fails with `mirror.source_unknown` when its server loses the
storage role or is known to lack `mirror_serve`, and with `mirror.delete_stalled` after 6 h
without progress.

## 4. Keys and scopes

Keys are 32 random bytes in hex, stored sealed in the gateway (a disk store without the secret
key refuses with `409 mirror.secret_key_required`). Only a key's SHA-256 travels to a storage
server; the key itself travels only to the server that holds it, in plaintext inside the TLS
WebSocket, and the agent seals it in its on-disk document cache (`transfer/cache_seal.go`).

| Identity | Issued | Deleted | Opens |
|---|---|---|---|
| `ai` (the AI server's **read key**, `mirror.read_key`) | On the server's first profile assignment; kept on reassignment | On unassignment | On each storage server, the profile's sources that server serves |
| `storage` (the storage server's **peer key**, `storage.mirror.peer_key`) | When the server first serves a source | When it serves none | On every **other** storage server, every source that server serves |

The peer key is what a storage server uses for peer routing during prefill and for fills
([§9](#9-prefill)). `POST .../servers/{id}/mirror/rotate-key` rotates every identity the
server holds (`404 mirror.not_found` when it holds none); the new grants reach the storage
servers with their next document.

## 5. The forwarder

The forwarder listens on `127.0.0.1:<mirror_client_port>`, plain HTTP. With **container access**
(a per-AI-server setting in the portal) it also listens on the `docker0` IPv4 address and
accepts only peers from the `docker0` or `br-*` subnets (the list cached for 2 s). It routes
`/<source>/<rest>` to `https://<endpoint>/v1/mirror/<source>/<rest>` (`http://` for an endpoint
the document marks `tls:false`), adding the read key. The read key never reaches a program: it
is neither in a file nor in an environment variable, and a `Location` under `/v1/mirror/` is
rewritten back to the forwarder's path.

- A request whose `Host` is a name other than `localhost`, `host.docker.internal` or
  `host.containers.internal` (not an IP literal) is refused with `421 mirror.bad_request`: a
  browser page that rebinds a name of its own to the forwarder's address cannot read through it
  with the agent's key. The two container names are accepted because `.internal` is reserved for
  private use and absent from public DNS, so no page can serve its own content under them.
- Only `GET` and `HEAD` (`405 mirror.method_not_allowed`). Request headers passed on: `Accept`,
  `Range`, `If-Range`, `If-None-Match`, `If-Modified-Since`, `User-Agent`.
- **Failover.** Each source carries its endpoints in failover order (the storage servers'
  priority, then server id, [§11](#11-documents-reports-and-budgets)). The forwarder moves to the
  next endpoint on a connection error, a timeout, a `5xx` or a `miss-offline` answer, and only
  before it sent response headers; a body that breaks off later aborts the client's connection.
  A failed endpoint is backed off for 30 s (a `miss-offline` answer is not), which only reorders:
  backed-off endpoints stay as the last resort. Timeouts: dial 5 s, TLS 10 s, response header
  120 s. When every endpoint fails it passes the last `miss-offline` answer, else the last `5xx`,
  else `502 mirror.upstream_failed`.
- **Status** per source in the `mirror_client` block: `ok` (the first endpoint is not backed
  off), `degraded` (a later endpoint is the first healthy one), `down` (none healthy, or no
  endpoint). A source the gateway sends with `endpoints: []` has no network path at all and is
  down; the portal shows `mirror.no_network_path` for it.

## 6. Client configuration

The agent derives the configuration from the profile's pypi sources (primary first, then the
extras in profile order), all pointing at the forwarder:

- **Files** (native, Linux and macOS): `$HOME/.config/pip/pip.conf` and
  `$HOME/.config/uv/uv.toml` of the agent's account. Every file the agent or `mirror-setup`
  writes starts with the marker line
  `# Managed by op-ai-server-agent (mirror). Remove this line to take ownership.` A file whose
  first line is anything else belongs to the user and is never written or removed (state
  `user_owned`). A profile without a pypi source removes the files the agent owns; without a
  mirror section at all (no profile) the forwarder stops listening, the owned files are removed
  and the environment is cleared.
- **Environment** for install scripts, the install helper and runtime children: `OP_MIRROR_URL`
  (the forwarder root), `OP_MIRROR_PYPI_URL`, `OP_MIRROR_PIP_INDEX_URL`, `PIP_INDEX_URL`,
  `PIP_EXTRA_INDEX_URL`, `UV_DEFAULT_INDEX`, `UV_INDEX`, `UV_INDEX_STRATEGY=unsafe-best-match`,
  and `OP_MIRROR_CA_FILE` (always empty: the forwarder speaks plain HTTP on loopback). An install
  script always gets `OP_MIRROR_PIP_INDEX_URL` and `OP_MIRROR_CA_FILE`, empty without a mirror.
  For a runtime child these are defaults: a name the spec's own environment sets wins.
- Source names follow `^[a-z0-9][a-z0-9-]{0,31}$`; `v1`, `r` and `files` are reserved.
- **Windows:** the native agent writes no pip or uv file (they read `%APPDATA%` there); its
  WSL distros are configured as in [§7](#7-wsl-distros).

- **Containers** started by the operator get no automatic environment. With container access
  on and the bridge listener bound, the agent reports `container_env`: the same environment the
  host gets (the list above, made by the same function), with the forwarder at the `docker0`
  address instead of `127.0.0.1`, so a container resolves exactly as the host does: the
  primary, the extras and `UV_INDEX_STRATEGY`. The portal prints it as an env file (one
  `NAME=value` per line) to pass with `docker run --env-file`. An entry over 32 KiB leaves it
  out; the gateway keeps at most 16 entries of `NAME=value` without control characters.

The `mirror_client` block reports per target (`native`, `wsl:<distro>`) a config state
(`current`, `user_owned`, `helper_outdated`, `pending`, `failed`) with each file's state
(`written`, `unchanged`, `user_owned`, `removed`), and the `mirror-setup` state read from
`/etc/op-ai-mirror/state.json` (`absent`, `current`, `outdated`, `unknown`). **`outdated`**
means what `mirror-setup` recorded no longer matches the client's document, which the portal's
command would change: another port; with a mirror section, another container access; and when
the system tools were set up, another pypi primary or other extras (in order), since the system
files name the sources. The status is computed against the current document on every report, for
the WSL rows too (from the setup state of the last pass), so a profile change shows at once. The
portal highlights an outdated target and asks to run its command again.

## 7. WSL distros

A Windows AI server's WSL distros (the ones its `install_wsl_roots` name; a runtime-only distro
gets no mirror configuration or environment) are configured through the install helper
([Storage Servers §20.4](storage-servers.md#204-wsl-install-targets)): `install-helper version`
lists the features `mirror_env` and `mirror_config`, and `install-helper mirror-config` writes
the pip and uv files under the running user's `$HOME` in the distro, or removes the owned ones
([Agent runtime §3.8](agent-runtime-manager.md#mirror-configuration-in-a-distro)). The entries
use `127.0.0.1` and rely on WSL's mirrored networking. The forwarder runs its own WSL pass every
minute and addresses only distros that `wsl.exe --list --running` shows: **the mirror never
starts the WSL VM**; a stopped distro is configured at the first pass after it starts. Each
helper call is bounded at 30 s. A helper without the features gives the state `helper_outdated`
and that distro no mirror environment.

## 8. System setup (`mirror-setup`)

The agent never writes system files. For the system-wide tools the portal shows, per Linux
target the agent reports (`native`, or `wsl:<distro>` with the helper binary inside the distro),
a command to run once:

```
sudo <agent binary> mirror-setup --port 7480 --system-tools --pypi pypi [--pypi-extra pytorch-cu128] [--containers]
```

The binary path comes from the AI server's report (it must be absolute, and is single-quoted
unless it is plainly safe). `mirror-setup` runs on Linux only, as root only, and never contacts
the network.

| Flag | Meaning |
|---|---|
| `--port N` | The forwarder's port (default 7480, `1024`..`65535`) |
| `--system-tools` | Write `/etc/pip.conf` and `/etc/uv/uv.toml` pointing at the forwarder |
| `--pypi NAME` | The primary pypi source (default `pypi`) |
| `--pypi-extra A,B` | Extra pypi sources in order |
| `--containers` | Record container access (needs `docker0`: "docker0 not found; is Docker installed?") |
| `--remove` | Undo everything recorded; takes no other flag |

`--apt`, `--oci`, `--docker`, `--exclusive` and `--apt-ignore-valid-until` belong to later
phases and exit with "--X is not supported by this agent version". Usage errors exit 2, other
failures 1.

**The contract:**

- Every run first restores what the previous run recorded, then applies the new flags, so a
  rerun with other flags never stacks changes.
- The state lives in `/etc/op-ai-mirror/state.json` (mode 0644 in a 0755 directory): port, flags,
  sources, each written file with its backup, and the directories it created. Each change is
  journaled in the state **before** it is made, so an interrupted run is undone by the next.
- An existing file the operator owns (or a link) is **moved to a backup** in
  `/etc/op-ai-mirror/backup/` (0700) before the managed file is written; while an earlier backup
  is kept, the next one is numbered `.1` to `.99`. A takeover over an earlier takeover leaves the
  older backup unreferenced in that directory.
- Directories it creates (`/etc/uv`) are made world-readable (0755) regardless of the umask, and a
  parent that other users cannot search is reported as a warning. A symlinked `/etc/uv` that
  points to a directory is followed; links are refused only inside `/etc/op-ai-mirror`.
- **`--remove` restores** each backup to its path; keeps a file the operator took over (the
  marker line removed), together with its backup; removes a directory only if it created it and
  it is still an empty real directory, never an operator's link or file that replaced it; then
  removes the state.

## 9. Prefill

A profile's prefill list holds entries `{type, spec}` (at most 500, 4 KiB per spec, 256 KiB in
all). `POST .../profiles/{id}/prefill-runs` starts a run (`409 mirror.prefill_running` while
the profile has an active one, `400 mirror.config_invalid` for an empty list). A change of what
the profile prefills supersedes the active run (`mirror.prefill_superseded`) and, while the list
holds entries, starts a run named after the change: `list_changed` (the entries or their order),
else `target_changed` (the target), else `sources_changed` (the profile's sources, their order or
the primary). A run therefore always resolves the profile as it is: its document is built from
the profile's current target and sources, and any change of them is a new run.

**Resolver choice.** Eligible are storage servers with the storage role that declare
`mirror_serve`, have effective internet, report every entry type with its tool usable, serve at
least one of the profile's sources and reach the others; the one serving the most sources wins,
then the lowest id. None is `409 mirror.no_resolver` for a manual start; a run started by a
profile change is recorded as failed with that code.

**The run on the resolver.** The agent opens an internal endpoint per run: plain HTTP on
`127.0.0.1:0`, every path below `/r/<32-byte hex token>/<source>/`. Sources it serves itself are
read from its own mirror with origin prefill; the others are proxied to the servers serving them
with its peer key, with the same 30 s failover; a run source no reachable server serves answers
`502 mirror.upstream_failed`. Each answer names its holder in
`X-OP-Mirror-Holder` (empty: the resolver itself). Per entry it runs one
`uv pip compile` against the profile's target, the indexes passed in uv's environment (not on the
command line) and `--no-python-downloads`; only plain name-based requirements are accepted. It
then downloads the wheels of every pin that match the target from the first profile source that
lists a matching one. Entry codes: `mirror.prefill_no_wheel`, `mirror.prefill_resolve_failed`,
`mirror.prefill_tool_missing`, `mirror.prefill_type_unsupported`, `mirror.upstream_failed`;
messages are fixed texts, never tool output. Bounds: uv 30 min, response header 120 s, idle 2 min.
A run fails only when it was cancelled, every entry failed, or it is too large.

**Fills.** The resolver reports the artifacts per source and holder. The gateway then gives
every other storage server serving a profile source a fill: **one holder per fill**, the holder
of the largest group. The filling agent takes each path through the source's adapter from the
holder (with its peer key), else from upstream when it is online. A peer fill checks the
artifact against the **holder's** project page, and that page replaces the local one. Paths the
holder does not have count as the fill's failures, and the next run fills them again.

**States and codes.** A run moves `queued → resolving → filling → done | failed`. Codes:
`mirror.resolver_lost` (the resolver lost eligibility), `mirror.prefill_too_large` (more than
20 000 paths, or more than 512 KiB of encoded artifacts), `mirror.prefill_superseded`,
`mirror.prefill_stalled` (a queued or resolving run without progress for 6 h),
`mirror.prefill_failed`, `mirror.not_found`. A fill fails on its own with
`mirror.prefill_stalled` after 6 h without progress, and with `mirror.source_unknown` at once
when its server loses the storage role or is known to lack `mirror_serve`. A filling run ends
`done` once every fill is done or failed, whatever made its fills fail and in whatever order:
fill failures, stalls included, do not fail the run, so the outcome never depends on the order
in which the reconcile meets its fills. The gateway reconciles
prefill work and cache deletes on mirror config writes, reports, capability changes and
declaration flips, and on the storage sweeper's tick (every 30 s), so stalled work ends within a
tick of its 6 h window even when no agent reports again.
`GET .../prefill-runs` lists the last 20 runs.

## 10. Endpoints and the network path

The gateway builds each AI server's endpoint list per source from the servers serving it,
including the AI server's own listener when it serves the source itself. An endpoint follows
the copy rule ([Storage Servers §16.3](storage-servers.md#163-network-path-and-transport)):
the mesh, else the LAN with TLS, or between loopback addresses; for the AI server's own listener
there is a plaintext `127.0.0.1` fallback only when that listener is plaintext. A TLS LAN
endpoint needs the client's LAN identity in the certificate rules, the same as copies. An
endpoint without a path is left out; a source left with none is sent as `endpoints: []`.
A change of a storage server's address or certificate does **not** push the AI servers'
documents; their poll interval bounds the delay, the same gap copies have.

## 11. Documents, reports and budgets

The mirror travels in the existing transfer document
([Storage Servers §8](storage-servers.md#8-the-transfer-document-and-reports),
[API surface §5.4](../reference/api-surface.md#54-the-transfer-document-and-report)). The gateway
lists the feature `storage_mirror`; without it the agent applies no mirror section.

- **`storage.mirror`** to a storage server that declares `mirror_serve` and holds the storage
  role: `internet`, `retention {mode, max_bytes}`, `sources` (name, type, config,
  redirect_hosts, credential_env), `keys` (key_sha256, kind, server_id, sources), `peer_key`,
  and the work: `prefill`, `fills`, `cache_deletes`.
- **`mirror`** to an AI server that declares `mirror_client`: `read_key`, `container_access`,
  `sources` (name, type, primary, endpoints `{server_id, host, port, tls, server_name}`). The
  `transfer_config` push goes to agents that declare `storage_role`, `storage_target` or
  `mirror_client`.
- **Report `mirror`**: `prefill` (run state, entry results, artifacts per source and holder),
  `fills` (done, failed counts), `cache_deletes` (entries, bytes).

**Budgets.** A document carries at most 64 prefill runs, 256 fills and 64 cache deletes, and at
most 640 KiB of work; the first item always fits. Work already delivered (with progress) goes
first, then the rest, each oldest first. The agent caps a prefill run's artifacts at 512 KiB
(beyond, the run fails `mirror.prefill_too_large` without paths) and the report's prefill part at
640 KiB, deferring what does not fit as a bare `running`. The gateway drops an over-bound report
mirror part on its own (64 runs, 256 fills, 64 deletes, 500 entries and 256 artifact groups per
run) and still ingests the jobs. A frame is 1 MiB: the rest of a report is assumed to fit in
about 380 KiB, which 1024 job rows do well.

**Aging and emission.** Stalls and delivery stamps count for a server with the storage role that
is not known to lack `mirror_serve`; a document carries the section only when the feature is
declared. The agent's latest `mirror` and `mirror_client` blocks live in gateway memory and win
over the stored copies (`server_transfer_capabilities.mirror_json`, `mirror_client_json`), which
serve after a restart.

**Deleting a server** reads its dependents first, then reconciles prefill work and the policies
and notifies the dependents; it is never refused. Removing the `ai` role is refused
(`409 server.role_in_use`) while a profile is assigned, removing `storage` while the server
serves sources.

## 12. Rights and the portal

| Action | Who |
|---|---|
| Read types, sources, profiles, prefill runs | System scope, or a manager of at least one storage server |
| Write sources and profiles, a storage server's mirror settings, an AI server's assignment, rotate a key | System scope only (`403 portal.principal_forbidden` otherwise) |
| Start a prefill run | System scope, or a manager of a storage server serving one of the profile's sources |
| Read a storage server's mirror | Its viewers and managers (`can_manage` tells which) |
| Delete a storage server's cache | Its managers (`403 storage.manage_forbidden` for a viewer) |
| Read an AI server's mirror | Who may view the server |

The read routes show other servers only as far as the caller may view them, the portal's
no-leak rule: for a caller without system scope, a source's `served_by` and a profile's
`assigned_servers` leave out the servers they cannot view, and a prefill run shows such a
resolver, fill server or fill holder with a blank id and name (the fill's progress stays; the
portal labels it "server not visible"). An AI server's mirror blanks a source's
`active_server_id` (the storage server its forwarder last used) when the caller cannot view that
server; the portal then shows `-`. A manager of one storage server thus learns nothing about
the rest of the fleet.

The portal's **Mirror** area is shown in system admin mode only. A storage server's page has a
mirror section (settings, usage, cache delete, prefill for the profiles that include a source it
serves); an AI server's page shows its profile, container access, per-source state, the config
and setup states and the `mirror-setup` commands. A cache delete shows only the state of its own
request: there is no list of deletes, and no cache browser ([§14](#14-phase-1-limits)).

## 13. NetBird and the trust model

**NetBird.** While policy management is on, the gateway reconciles one policy per storage server
that serves a source, `op-gw-mirror-<storage server id>`
([Networking §14](networking-mesh.md#14-storage-mirror-policies-op-gw-mirror)): accept, TCP,
unidirectional rules on its listen port, from each AI server whose profile holds a source it
serves (and is not known to lack `mirror_client`), and from every other storage server that
serves a source. There is no linger.

**Trust model.** The mirror guarantees completeness and integrity, not trust:

- Every file is checked against the hash its index publishes, a file without one is refused,
  signed metadata reaches clients unchanged, and rewritten unsigned pages keep every hash. What
  an upstream index publishes is trusted as published.
- Reads need a key: a per-AI-server read key or a storage server's peer key, each scoped
  ([§4](#4-keys-and-scopes)). The storage server is not an open proxy
  ([§3.3](#33-the-upstream-fetcher-no-open-proxy)).
- On an AI server **any local process can use the forwarder** on loopback, and with container
  access on, any container on the Docker bridges; the forwarder adds the key for them. The read
  key's scope bounds what they can reach.
- A fill trusts the holder's project page; the holder is a storage server the administrator
  configured, reached with a peer key.
- `--apt-ignore-valid-until` (a later phase) will be the operator's own trade-off.
- Prefill lists are administrator input; `uv` runs with the storage agent's rights.

## 14. Phase-1 limits

- **pypi only.** The `huggingface`, `files`, `apt`, `oci`, `conda`, `npm` and `maven` types are
  later phases; so are their tool settings and client files.
- `mirror-setup` refuses the later flags (`--apt`, `--oci`, `--docker`, `--exclusive`,
  `--apt-ignore-valid-until`) with "not supported by this agent version".
- No sync between storage servers: the `sync` column of `mirror_sources` exists unused (the
  portal shows it read-only as "phase 5, inactive"), and peers share artifacts only through
  prefill fills.
- No cache browser and no list of cache deletes in the portal. A prefix delete names the key
  layout instead: `simple/<project>/` for pages, `files/<project>/` for files.
- No per-AI-server usage view: the read key identifies the AI server to the storage agent, but
  the portal shows usage per source and storage server only.
- A source rename is a new source to the caches: the storage servers keep the old name's
  entries (under `keep` they still count against the cap) until a cache delete of the old name.
- Native Windows and macOS programs are not configured: the Windows agent writes no native file
  (its WSL distros are configured), and `mirror-setup` runs on Linux only.
- Query strings on index file links are dropped when a page is rewritten, so an index that
  authenticates its file downloads through link queries (signed URLs) is not supported.
- The PyTorch index roots are HTML with root-relative links that break under the mirror; `pip`
  and `uv` never read an index root, only project pages.

**Known residuals.** An address or certificate change reaches AI servers only at their next
poll ([§10](#10-endpoints-and-the-network-path)). A fill's integrity rests on the holder's page,
and one holder serves a fill ([§9](#9-prefill)). The report budget assumes the non-mirror part of
a report stays under about 380 KiB ([§11](#11-documents-reports-and-budgets)). The key grants
are outside the storage document's work budget, so a storage server with a few thousand mirror
clients would outgrow the 1 MiB frame. A cache delete does not stop a fetch already in flight:
an artifact committed after the delete stays until the next delete.

## 15. Error codes

Storage listener and forwarder: `mirror.unauthorized`, `mirror.source_unknown`,
`mirror.source_forbidden`, `mirror.host_not_allowed`, `mirror.integrity_unknown`,
`mirror.integrity_failed`, `mirror.space_exhausted`, `mirror.upstream_failed`, `mirror.io_failed`,
`mirror.method_not_allowed`. Prefill, fills and deletes: see [§9](#9-prefill) and
[§3.5](#35-cache-deletes). Portal API: see
[API surface](../reference/api-surface.md#storage-mirror).

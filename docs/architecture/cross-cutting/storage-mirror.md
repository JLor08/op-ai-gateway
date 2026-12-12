# Storage Mirror: Pull-Through Package and File Cache, Forwarder, Prefill and System Setup

A storage server with a mirror directory also serves **package indexes, Hugging Face
repositories, plain file downloads, apt archives and OCI registries** to the AI servers: a pull-through cache inside the
storage agent that fetches from the upstream on a miss (while it may go online), verifies every
file against the hash the upstream publishes, keeps it, and serves it from then on also when the
internet is gone. AI servers reach it through a **forwarder** of their own agent on `127.0.0.1`,
so `pip`, `uv`, `huggingface_hub`, `apt-get`, `docker`, install scripts and runtime children use
the mirror without knowing where the storage servers are (each OCI source on a forwarder port of
its own); the agent writes the user-level pip and uv configuration for it, and a one-time `sudo`
command (`mirror-setup`) points the system-wide tools, apt and the Docker daemon at it. An
administrator defines **sources** (an upstream of a source type) and **profiles** (the sources an
AI server uses, their order and a prefill list); a **prefill run** resolves the list once and
fills every storage server serving the profile's sources, so an AI server can install offline
what was prefetched for it. A storage server's viewers can **browse its cache**, and its managers
delete single entries or everything below a prefix.

Five source types ship: `pypi` (a PEP 503/691 simple index, [§3.2](#32-source-types-and-the-pypi-adapter)),
`huggingface` (the Hugging Face Hub as `huggingface_hub` uses it, [§3.6](#36-the-huggingface-adapter)),
`files` (plain files below a base URL, such as GitHub release assets, [§3.7](#37-the-files-adapter)),
`apt` (a Debian or Ubuntu archive as `apt-get` uses it, [§3.9](#39-the-apt-adapter)) and `oci`
(an OCI registry for image pulls, [§3.10](#310-the-oci-adapter)).
What the mirror does not do is listed in [§14](#14-limits). The storage server, its listener,
roles, rights and the transfer document are described in [Storage Servers](storage-servers.md);
this chapter builds on them.

Decision records: [ADR-140](../09-architecture-decisions.md#adr-140--the-storage-mirror-is-a-pull-through-cache-inside-the-storage-agent-reached-through-a-local-forwarder-with-per-ai-server-read-keys-source-types-are-agent-adapters-system-setup-is-a-one-time-manual-sudo-command)
(the storage mirror is a pull-through cache inside the storage agent, reached through a local
forwarder with per-AI-server read keys; source types are agent adapters; system setup is a
one-time manual `sudo` command) and
[ADR-141](../09-architecture-decisions.md#adr-141--hugging-face-and-plain-files-join-the-storage-mirror-the-mirror-answers-hugging-face-resolve-itself-files-may-be-stored-unverified-only-through-a-descriptor-gated-core-path-and-the-cache-browser-is-a-requestresult-pair-of-the-transfer-document)
(Hugging Face and plain files: the mirror answers Hugging Face `resolve` itself, files may be
stored unverified only through a descriptor-gated core path, and the cache browser is a
request/result pair of the transfer document) and
[ADR-142](../09-architecture-decisions.md#adr-142--apt-and-oci-join-the-storage-mirror-apt-index-files-are-verified-against-the-stored-release-and-kept-under-their-by-hash-key-pool-files-against-a-bounded-index-of-the-held-packages-files-each-oci-source-gets-its-own-forwarder-port-from-a-gateway-assigned-offset-and-the-mirror-fetches-registry-pull-tokens-itself)
(apt and OCI: apt index files are verified against the stored release and kept under their
by-hash key, pool files against a bounded index of the held `Packages` files; each OCI source gets
its own forwarder port from a gateway-assigned offset, and the mirror fetches registry pull tokens
itself). They build on
[ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)
(desired-state documents, results reported upward) and
[ADR-136](../09-architecture-decisions.md#adr-136--storage-copy-reachability-is-a-gateway-managed-netbird-family-with-a-24-h-linger)
(a gateway-managed NetBird family per storage server).

## Intent, guarantees and the approaches taken

AI servers in an isolated network cannot reach pypi.org or huggingface.co, and an engine install
(a vLLM or SGLang virtual environment, [Storage Servers §20](storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots))
downloads hundreds of wheels, a model download tens of gigabytes. The mirror moves those
downloads to the storage servers, which may go online (or may have been filled while online), and
makes them complete and verifiable.

The design treats these as failures even if everything else works:

- a file reaching a client whose published hash was not checked, or whose upstream publishes
  none; the one stated exception is a `files` source, whose upstream publishes no hash: its file
  is stored **marked unverified** unless a prefill entry names its SHA-256 ([§3.7](#37-the-files-adapter));
- signed metadata changed on its way to a client, or a rewritten unsigned page that lost a hash;
- a client sent away from the mirror: a Hugging Face client redirected to a CDN or handed a Xet
  content address it would download from directly ([§3.6](#36-the-huggingface-adapter)), or a
  registry client redirected to a blob CDN or handed a token challenge ([§3.10](#310-the-oci-adapter));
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
| How source types are added | **Agent adapters** that describe themselves (fields, presets, target fields, the `primary` and `unverified` flags) in the capability report ([§3.2](#32-source-types-and-the-pypi-adapter)); the gateway validates against the reported descriptor | Types hard-coded in the gateway: every new type would need a gateway release in step with the agents |
| How a Hugging Face download stays on the mirror | **The mirror answers `resolve` itself** with the file and the headers `huggingface_hub` reads, following the hub's redirects to its CDN on its own ([§3.6](#36-the-huggingface-adapter)) | Passing the CDN redirect to the client: the client would leave the mirror and fail offline |
| How files without a published hash are handled | **Stored marked unverified**, only for a type whose descriptor sets `unverified`, through a separate cache entry point; a prefill entry's SHA-256 verifies them ([§3.7](#37-the-files-adapter)) | Refusing every unhashed file: GitHub releases and similar downloads could not be mirrored at all |
| How the cache is browsed | **A list request in the transfer document and its result in the report**, held in gateway memory and polled by the portal ([§3.8](#38-cache-listings), [§12](#12-rights-and-the-portal)) | A new WebSocket frame pair: a second channel; the gateway reading the storage listener: it is not on the data path and has no key for it |
| How apt index files are checked and kept | **Against the stored release, under their by-hash key**; a pool file against a bounded in-memory index of the held `Packages` files ([§3.9](#39-the-apt-adapter)) | Keying index files by path: the path changes content with every release; a rebuilt global pool map: unbounded memory and a rebuild after every restart |
| How a registry client reaches an OCI source | **A forwarder port of its own per OCI source** (the agent's base port plus a gateway-assigned offset, [§5](#5-the-forwarder)), and the mirror fetches the registry's pull tokens itself ([§3.10](#310-the-oci-adapter)) | One port with a path prefix: a registry client addresses a host and port, and Docker's `registry-mirrors` takes only a root URL; passing tokens or CDN redirects to clients: they would leave the mirror and fail offline |
| How system tools are pointed at it | **A one-time manual `sudo` command** that the portal prints ([§8](#8-system-setup-mirror-setup)) | The agent writing `/etc`: the agent must not run as root ([ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)); a privileged helper doing it on the gateway's word: the gateway would then write system files |
| How work reaches agents | **Sections of the existing transfer document** and parts of its report ([§11](#11-documents-reports-and-budgets)) | A second document and frame: a second delivery and acknowledgement path for the same agents |

The whole feature ships behind feature flags ([§11](#11-documents-reports-and-budgets)): an
agent that does not declare them is delivered nothing, and the portal hides what it cannot do.

## 1. Components

- **Gateway** (`portal/service_mirror*.go`): sources, profiles, per-storage-server settings,
  per-AI-server assignment and keys, prefill runs, fills, cache deletes and cache listings, the
  documents, the NetBird family `op-gw-mirror-<storage server id>`, the port offsets of the
  profiles' OCI sources. Persisted by migrations 133 to 135
  ([data model](../reference/data-model.md#storage-mirror)); cache listings live in memory only.
- **Storage agent** (`server-agent/internal/mirror/...`): the store, the upstream fetcher, the
  `pypi`, `huggingface`, `files`, `apt` and `oci` adapters, the `/v1/mirror/` routes on the
  storage listener, the prefill runner (with `uv` and `apt-get`), fills, cache deletes and cache
  listings. Active while `mirror_dir` is set;
  it then declares `mirror_serve` and `mirror_cache_list`.
- **AI server agent** (`server-agent/internal/mirror/forward`, `.../clientcfg`): the forwarder
  and its per-source OCI listeners, the user-level pip and uv files, the environment for install
  scripts and runtime children, the WSL distros' files through the install helper. Active while
  `mirror_client` is on; it then declares `mirror_client` and `mirror_oci_ports`.
- **`mirror-setup`**, a subcommand of the agent binary that an operator runs once with `sudo`
  on a Linux AI server: the system-wide pip, uv and Hugging Face settings, apt's sources and the
  Docker daemon's `daemon.json` ([§8](#8-system-setup-mirror-setup)).
- **Portal**: the Mirror area (sources, profiles with structured prefill editors, prefill runs),
  the mirror settings and the cache browser of a storage server, and the mirror status of an AI
  server ([§12](#12-rights-and-the-portal)).

## 2. Local hard switches

Two agent settings are local opt-ins that nothing the gateway sends can turn on
([config-env](../reference/config-env.md#agent-op_agent_)):

- **`mirror_allow_internet`** (default `false`) on the storage server. The mirror's
  **effective internet** is the gateway's `internet` setting for the server **and** this
  switch. Off, the mirror serves only what its store holds and answers a miss with a `404` plus
  `X-OP-Mirror: miss-offline`; it never contacts an upstream. The portal shows both values and
  the effective one.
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
none), `mirror_tool_uv` (the absolute `uv` path pypi prefill uses), `mirror_tool_apt_get` (the
absolute `apt-get` path apt prefill uses; it counts only on a Debian-family storage server, whose
`/etc/os-release` names `debian` in `ID` or `ID_LIKE`; the `huggingface`, `files` and `oci` types
need no tool), `mirror_client_port` (the forwarder's port, default `7480`, `1024`..`65535`) and
`mirror_client_oci_base_port` (the first port of the per-source OCI listeners, default `7481`,
`1024`..`65535`, [§5](#5-the-forwarder)).

## 3. The storage side

### 3.1 Routes and authorization

The storage listener ([Storage Servers §9](storage-servers.md#9-the-storage-listener)) serves
`GET` and `HEAD /v1/mirror/{source}/{path...}`; any other method is `405`. Each request carries
`Authorization: Bearer <key>`. The checks run in this order:

1. no key, or a key whose SHA-256 matches no grant (compared in constant time against every
   grant): `401 mirror.unauthorized` with `WWW-Authenticate: Bearer`;
2. a source the server does not serve: `404 mirror.source_unknown`;
3. a key whose scope does not include the source: `403 mirror.source_forbidden`.

The source's adapter then answers (an `oci` source's registry API lies below
`/v1/mirror/<source>/v2/`). A `storage` key that sends `X-OP-Mirror-Origin: prefill`
records what it fetches as prefill ([§3.4](#34-store-and-retention)); any other read is
on-demand. Two more request headers are read by the adapters: `X-OP-Mirror-Base` (the
client-visible base URL of the source, which the forwarder and the internal prefill endpoint set,
[§3.6](#36-the-huggingface-adapter)), and, only with prefill origin, `X-OP-Mirror-Expect-SHA256`
(the hash a files prefill entry names, [§3.7](#37-the-files-adapter)).

### 3.2 Source types and the pypi adapter

A source type is an **adapter** in the agent. Each reports a descriptor in the storage agent's
`mirror` capability block: `type`, `adapter_version`, the prefill `tool` (empty for a type that
needs none), its `config_fields`, `target_fields` and `presets`, and three flags: **`primary`** (a
profile holding sources of the type names exactly one of them primary, the source a target's
setup points at), **`unverified`** (the type may store artifacts without a published hash;
only `files` sets it) and **`own_port`** (a profile's sources of the type get a gateway-assigned
port offset and a forwarder listener of their own on the AI servers, because a client of the type
addresses a host and port, not a path prefix; only `oci` sets it, [§5](#5-the-forwarder),
[§11](#11-documents-reports-and-budgets)). The gateway's type list (`GET /api/portal/mirror/types`) is the union over
the storage servers, the highest `adapter_version` per type, and a source's config is validated
against it; a stored source whose config no longer validates is not served. A `pypi` descriptor
of adapter version 1 (from a 0.30.0 agent, which predates the flag) is read as `primary`.

| Type | Adapter version | Tool | Base URL field | `primary` | `unverified` | `own_port` | Presets |
|---|---|---|---|---|---|---|---|
| `pypi` | 2 | `uv` | `index_url` | yes | no | no | `pypi`, `pytorch-cu126`, `pytorch-cu128`, `pytorch-cpu` |
| `huggingface` | 1 | none | `endpoint` | yes | no | no | `hf` ([§3.6](#36-the-huggingface-adapter)) |
| `files` | 1 | none | `base_url` (plus `mutable_paths`) | yes | yes | no | `github` ([§3.7](#37-the-files-adapter)) |
| `apt` | 1 | `apt-get` | `base_url` (plus `suite_suffixes`, `components`) | no | no | no | `ubuntu`, `ubuntu-security`, `debian`, `debian-security` ([§3.9](#39-the-apt-adapter)) |
| `oci` | 1 | none | `base_url` (plus `auth_host`, `library_prefix`) | no | no | yes | `dockerhub`, `ghcr`, `nvcr` ([§3.10](#310-the-oci-adapter)) |

The `pypi` adapter serves the PEP 503 and PEP 691 simple API below `/<source>/`:

| Route | Behaviour |
|---|---|
| `simple/` | The index root, stored as fetched; fresh for 1 h |
| `simple/<project>/` | A project page (JSON preferred upstream, HTML accepted), every file link rewritten page-relative to `../../files/<project>/<host>/<path>` with its hash fragment and every other field kept; fresh for 10 min. A page stored as JSON is answered as JSON only to a client whose `Accept` asks for `application/vnd.pypi.simple.v1+json` or `…latest+json`; any other client (an older pip) gets a PEP 503 HTML page rendered from it (hash fragment, `data-requires-python`, `data-yanked`, `data-dist-info-metadata`/`data-core-metadata`). A page stored as HTML is served as stored. The answer carries `Vary: Accept` |
| `files/<project>/<host>/<path...>` | A file, verified against the sha256 the stored page publishes for it |
| `files/.../<file>.metadata` | The PEP 658 metadata file, verified against its own published hash |

A link to a host that is not allowed (by the fetcher's own rule, wildcard redirect hosts
included, [§3.3](#33-the-upstream-fetcher-no-open-proxy)), or that is not `https`, is dropped from
the page. Offline, the last good copy of a page is served whatever its age. Presets: `pypi`
(`https://pypi.org/simple`, redirect host `files.pythonhosted.org`) and `pytorch-cu126`,
`pytorch-cu128`, `pytorch-cpu` (`https://download.pytorch.org/whl/<variant>`, redirect host
`download.pytorch.org`, variant group `pytorch`). A profile's target has `platform`
(`linux-x86_64` or `linux-aarch64`), `python_version` (`3.N`) and `manylinux` (`2_17` to `2_40`,
default `2_28`); `apt` adds `codename` and `arch` ([§3.9](#39-the-apt-adapter)) and `oci` adds
`oci_platform` ([§3.10](#310-the-oci-adapter)), named apart from pypi's `platform` because the
gateway checks a field name against every type of a profile; the `huggingface` and `files` types
have no target fields.

**Signed metadata is never rewritten.** An adapter passes signed metadata to the client byte
for byte; only unsigned pages are rewritten, and a rewrite keeps every hash. The pypi indexes
publish no signed metadata, so the rule applies to the index root (stored as fetched) and the
metadata files (served as published); the project pages are unsigned and rewritten. The Hugging
Face tree pages are unsigned too; their rewrite drops only `xetHash` ([§3.6](#36-the-huggingface-adapter)).
The apt release files (`InRelease`, `Release`, `Release.gpg`) and OCI manifests are passed
through unchanged and never rewritten ([§3.9](#39-the-apt-adapter), [§3.10](#310-the-oci-adapter)).

### 3.3 The upstream fetcher: no open proxy

- Only `https`, through no proxy (`Proxy: nil`), TLS 1.2 or newer.
- **The host allowlist** is the source's base host plus its `redirect_hosts` (at most 16). A
  redirect host is a bare host name or a **wildcard `*.<domain>`** whose domain has at least two
  labels: it matches one or more labels before `.<domain>`, never the domain itself, and `*.co`
  matches nothing. The gateway accepts a redirect host only in these two forms. At most 5
  redirects, each to an allowed host; anything else is `502 mirror.host_not_allowed`. The fetcher
  never fetches a URL a client names: a client names a source and a path, and the adapter maps
  that to the source's own base URL. Wildcards exist because huggingface.co redirects a download
  to a regional CDN host below `hf.co`, so a fixed list would break downloads by region.
- A source's `credential_env` names an environment variable of the storage agent; its value is
  read per request and sent as `Authorization` to the base host only, never to a redirect host.
  The one exception is `oci`: its value (`user:token`) goes as `Basic` to the registry's token
  realm only, the base host or the source's `auth_host`, and the registry itself gets only the
  pull token ([§3.10](#310-the-oci-adapter)).
  The gateway stores only the name, and shows it only to the storage server's managers. The name
  must start with **`OP_MIRROR_CRED_`**: the gateway chooses the variable and the base URL, so
  without a namespace a gateway administrator could make the agent send its own secrets
  (`OP_AGENT_*`) or the variable `storage_hf_token_env` names to a host of their choice. The
  gateway refuses any other name (`400 mirror.config_invalid`, naming the field), and the agent
  refuses it on its own: it sends no credential and logs one warning naming the variable, never
  a value.
- An idle timeout of 2 min, and metadata bodies capped at 256 MiB.
- An upstream error answer keeps only its status and the headers `X-Error-Code` and
  `X-Error-Message`, each cut to 256 bytes of printable ASCII; it is marked as coming from
  another host than the base host when a followed redirect led there (a CDN's answer is not the
  upstream's own).

**What a file is verified against.** A file is stored only after its bytes matched:

| Type | Artifact | Verified against |
|---|---|---|
| `pypi` | A wheel or sdist, a `.metadata` file | The `sha256` the stored project page publishes for it |
| `huggingface` | An LFS file | The SHA-256 in `lfs.oid` of its entry in the tree page of its directory at the commit, and its size |
| `huggingface` | Any other file | The git blob id in `oid` of that entry (SHA-1 over `blob <size>\0` and the bytes) and its size |
| `files` | Any file | The `sha256` of a prefill entry naming it; else nothing: it is stored and served **marked unverified** ([§3.7](#37-the-files-adapter)) |
| `apt` | An index file below `dists/<suite>/` (`Packages`, `Translation`, …) | The SHA-256 the suite's stored release (`InRelease` or `Release`) lists for it ([§3.9](#39-the-apt-adapter)) |
| `apt` | A package file below `pool/` (`.deb`, `.udeb`, `.ddeb`) | The SHA-256 a held `Packages` file of the source lists for it |
| `oci` | A manifest by digest, a blob | Its `sha256` digest ([§3.10](#310-the-oci-adapter)) |
| `oci` | A tag manifest | The registry's `Docker-Content-Digest` when it sends one; stored with its own SHA-256, the digest it is served with and the key of its digest copy |

Adapter failures answer with a code:

| Failure | Answer |
|---|---|
| A redirect or file host outside the allowlist | `502 mirror.host_not_allowed` |
| The upstream publishes no hash for the file (never for `files`) | `409 mirror.integrity_unknown` (never served) |
| Hash mismatch | `502 mirror.integrity_failed`, or the connection is aborted once bytes were sent |
| Quota reached under `keep` | `507 mirror.space_exhausted` |
| Upstream unreachable or `5xx` | `502 mirror.upstream_failed` |
| A malformed path or query (`huggingface`, `files`, `apt`) | `400 mirror.bad_request` (for `oci` the OCI errors of [§3.10](#310-the-oci-adapter)) |
| A `files` path that names a moving pointer | `409 mirror.mutable_path` |
| Anything else | `500 mirror.io_failed` |
| A miss while effective internet is off | `404` with `X-OP-Mirror: miss-offline` (pypi's own `404`; for Hugging Face without `X-Error-Code`; for `oci` an OCI error body) |

### 3.4 Store and retention

Content-addressed blobs (`blobs/sha256/<2 hex>/<hash>`) with a journal per source, every access
through `os.Root` below `mirror_dir`. A blob is renamed into place before its index record is
written, so a record never names a missing blob. Entries are **artifacts** (immutable files) or
**meta** (replaceable pages, never evicted), and record their origin: on-demand, prefill or sync.
An entry stored without a checked hash carries the **`unverified`** mark in its record (its
SHA-256 is then only what the store computed); a later request that publishes the hash compares
it, and a match clears the mark, but only while the key still holds that content.

**Origin.** What a prefill request fetches is stored with origin prefill, metadata documents
included. A prefill request served from an on-demand entry marks it prefill, as does a path a
prefill run reports or a fill takes, so a copy stored on demand becomes part of the prefill that
found it; prefill and sync entries keep their origin.

**One download per key.** Concurrent misses share one fetch, and every caller streams the bytes
as they arrive. A caller with a hash joins a download only when it verifies exactly what that
caller asks for (an equal check) and never joins an unverified one; otherwise it waits for that
download to end and looks again. The download runs under its own context and is cancelled only
when no stream of it remains.

**Serving.** A complete stored blob is served with `HEAD`, `Range` and `Accept-Ranges: bytes`. A
download in flight is served whole (`200`, `Content-Length` when known) and sends no
`Accept-Ranges`; a `HEAD` lets it run to completion. The one exception is a client resuming a
partial file: a `GET` with a single open-ended `Range: bytes=N-` (and no `If-Range`) on a
download in flight of known size is answered `206` from byte N once N bytes have arrived, or `416`
when N is not below the size, and the download keeps running even when that client leaves while
waiting. Any other `Range` form on a download in flight is served whole. The last byte is held
back until the download ended cleanly, so a client never receives a body that looks complete
before it was verified.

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
(`POST .../mirror/cache-deletes` with `{source, prefix, exact}`, a prefix of at most 1024 bytes of
printable UTF-8; an empty prefix covers the whole source). With **`exact: true`** the delete
removes only the one entry whose key is the prefix (an exact delete needs a non-empty prefix);
the cache browser's row button sends it ([§12](#12-rights-and-the-portal)). The flag is persisted
with the delete (migration 134), because a delete may wait in the document until the agent acts
on it. The source must be a valid name but need not be served any more, so a leftover cache of an
unserved source stays deletable. The request is refused (`400 mirror.config_invalid`) only when
the agent is known to lack `mirror_serve` or the server serves no source at all. An exact delete
also needs an agent known to declare `mirror_cache_list`, else
`409 mirror.cache_list_unsupported` as for a listing; a prefix delete needs only `mirror_serve`.
The delete travels in the document: a prefix delete in `cache_deletes {id, source, prefix}`, an
exact one only in its own array `cache_entry_deletes {id, source, key}` and only to a server that
declares `mirror_cache_list`. The split keeps a downgraded agent safe: an agent before 0.31.0
knows only `cache_deletes`, would read any exact delete there as a prefix delete (every key
starting with the named key), and ignores the unknown array, also when it restarts from its
disk-cached document ([ADR-141](../09-architecture-decisions.md)). The agent runs a delete in the
background, once per id, and reports the entries and bytes removed in the report's
`cache_deletes` by id, for both arrays (an exact delete of a missing key removes nothing and is
done). A pending delete fails with `mirror.source_unknown` when its server loses the storage role
or is known to lack `mirror_serve`; an exact one fails with `mirror.cache_list_unsupported` when
its server is known to lack `mirror_cache_list` (downgraded after the delete was queued), while an
unknown declaration holds it back (not carried, its clock not started) until the declaration
arrives. Any delete fails with `mirror.delete_stalled` after 6 h without progress.

### 3.6 The huggingface adapter

The `huggingface` adapter serves the Hugging Face Hub (huggingface.co or a compatible endpoint,
config field `endpoint`) as `huggingface_hub` and the libraries built on it use it with
`HF_ENDPOINT` pointing at the mirror ([§6](#6-client-configuration)). Its routes below
`/<source>/`:

| Route | Behaviour |
|---|---|
| `api/{models,datasets}/<repo>` and `.../revision/<rev>` | Repo metadata, passed through as published under a canonical query (`blobs` and `securityStatus` as booleans, at most 32 letter-only `expand` values sorted and deduplicated, every other parameter dropped). Fresh for 10 min for a branch or tag revision; at a commit id it never changes. The revision document resolves a branch or tag to its commit; offline, the last good copy answers whatever its age |
| `api/{models,datasets}/<repo>/tree/<rev>[/<dir>]` | A tree page **at the revision's commit**, stored forever under the canonical tree query (`recursive` and `expand` always, `cursor` of at most 2048 printable bytes (the hub's cursors are base64 of a base64 JSON object naming the last file, so they grow with the file name and exceed a few hundred bytes for a deep path) and `limit` 1..1000 when set; the booleans in any case of `true`/`false`/`1`/`0`; a repeated or malformed one is `400 mirror.bad_request`). Stored **without `xetHash`**; a next page is announced in `Link` (below) |
| `[datasets/]<repo>/resolve/<rev>/<path>` | A file at the revision's commit (below) |

A repo id is an optional `<namespace>/` and a name, each 1 to 96 bytes of `[A-Za-z0-9._-]`
starting alphanumeric; a revision is 1 to 128 bytes of `[A-Za-z0-9._/-]` without `..` (a quoted
`refs%2Fpr%2F1` is one segment). A decoded request path over 1024 bytes, not valid UTF-8, or with
`?` or a control character (`unicode.IsControl`, the gateway's rule for a cache key, so every
stored key can be listed and deleted) is `400 mirror.bad_request`; a `spaces/` path, or any other
path, is `404`.

**`resolve`.** The revision is resolved to its commit; the file's hash and size
come from its entry in the tree page of its parent directory at that commit (following that
listing's stored next pages, at most 1000): `lfs.oid` (SHA-256) for an LFS file, otherwise the
git blob id `oid` ([§3.3](#33-the-upstream-fetcher-no-open-proxy)). The parsed pages are kept in
memory (at most 20 000 in total, each page counting its file entries plus one, so pages without
files are bounded too; least recently used out, shared by the source's on-demand and prefill
handlers), so a `HEAD` and `GET` of one file, or the files of one snapshot,
do not read and parse every page again; a kept page is used only while the stored page is still
the blob it was parsed from, so a cache delete of the page (or a replaced page) is read again. The answer carries what
`huggingface_hub` reads of a file answer: `X-Repo-Commit` (the commit), `ETag` and
`X-Linked-Etag` (the published hash, quoted) and `X-Linked-Size`. **The client is never
redirected:** `HEAD` is answered `200` from the metadata alone (with `Content-Length`, without
`Accept-Ranges`, never fetching the file), and `GET` serves the stored file or, on a miss, fetches
`<endpoint>/[datasets/]<repo>/resolve/<commit>/<path>` itself, following the hub's redirects (a
relative one to its resolve cache, one to a CDN host) within the allowlist, verifying and storing
it. An error answer goes without the file headers, so a client never takes an error for a file at
that commit. In-flight downloads resume as [§3.4](#34-store-and-retention) describes. The `Accept`
a Xet-aware client sends is ignored.

**`xetHash` is stripped** from every stored tree page: `huggingface_hub` downloads a file over Xet
straight from a cached tree entry that carries one, bypassing the mirror. The published `oid` and
`lfs.oid` stay as published; only the Xet content address goes. The client environment also sets
`HF_HUB_DISABLE_XET=1`.

**The base header and `Link`.** `huggingface_hub` follows a
tree page's `Link: <url>; rel="next"` verbatim, so the URL must be absolute and point at whatever
the client used. Pages are stored with the upstream's `Link`, and the answer carries a rewritten
one: absolute below the request's `X-OP-Mirror-Base` when that is valid (http or https, a host
without userinfo, a path ending in `/<source>/`, at most 512 bytes of printable ASCII without
space, quote, angle bracket, comma, semicolon, backslash, `?` or `#`), else a query-only
reference that resolves against the request URL. The forwarder always sets the header to
`http://<Host>/<source>/` (replacing any value a client sent; its `Host` is already restricted,
[§5](#5-the-forwarder)); the internal prefill endpoint sets its own `/r/<token>/<source>/` base
and does **not** pass it to peers, whose relative `Link` the prefill resolves against its own
request URL.

**Errors.** An upstream `401`, `403` or `404` **from the hub itself** keeps its status and the
hub's `X-Error-Code` and `X-Error-Message`, with the body `{"error": <message>}`, so
`huggingface_hub` raises `GatedRepoError`, `RepositoryNotFoundError` and the like. This is the
one place upstream text reaches an answer: only the client's answer, cut to 256 bytes of
printable ASCII, never logged and never put in a report. The same status from a redirect host (a
CDN refusing an expired signed URL) is not the hub's answer and stays
`502 mirror.upstream_failed`. A file not listed in its directory at the commit is `404` with
`X-Error-Code: EntryNotFound` -- only when the listing ends (its last page names no next page).
A listing that does not end (a next page that names an earlier one, or more than 1000 pages) or
names an unusable next page is `502 mirror.upstream_failed`, never `EntryNotFound`, which
`huggingface_hub` records as a missing file (`.no_exist`) and stops asking for. A listed entry without a usable hash is
`409 mirror.integrity_unknown`. A miss offline is a plain `404` with `X-OP-Mirror: miss-offline`
and **no** `X-Error-Code`, so the client does not report the repository as missing.

**Preset `hf`:** `endpoint` `https://huggingface.co`, redirect hosts `*.hf.co`,
`cdn-lfs.huggingface.co`, `cdn-lfs-us-1.huggingface.co`, `cdn-lfs-eu-1.huggingface.co`. The hub
redirects LFS downloads to regional CDN hosts below `hf.co`; the `cdn-lfs` hosts serve older
links.

### 3.7 The files adapter

The `files` adapter serves plain file downloads below a base URL (config field `base_url`; GitHub
release assets, for one). Every path below `/<source>/` is a file: the store key is the decoded
path and the upstream URL is the base URL plus the escaped path. A path must be 1 to 1024 bytes
of UTF-8 without an empty, `.` or `..` segment, `?` or a control character (`unicode.IsControl`,
as for huggingface), and a request with any query
(even an empty `?`) is refused: both `400 mirror.bad_request`, since a query string would make two
keys of one file and a signed URL's query would be stored as part of the key.

**Moving pointers** (`releases/latest`, a branch archive) are refused with
`409 mirror.mutable_path`, as a cached copy would silently go stale. The source's
`mutable_paths` holds comma-separated `path.Match` patterns (at most 1024 bytes of
`[A-Za-z0-9._*/,-]`), each matched against every segment prefix of the path (`a`, `a/b`, …); a
malformed pattern matches nothing.

**The unverified rule.** The upstream publishes no hash, so what is fetched on demand is stored
**unverified** ([§3.4](#34-store-and-retention)). This is possible only because the type's
descriptor sets `unverified`: the agent copies the flag into the source, and the cache's
unverified entry point refuses any source without it, while its checked entry points refuse an
empty hash on every source. A `pypi` or `huggingface` source therefore cannot store an unverified
file, by construction. A prefill request that names the file's hash
(`X-OP-Mirror-Expect-SHA256`, honoured only with prefill origin) is verified against it, and a
stored entry with another hash, unverified or not, is removed and fetched again, once; if it
comes back with another hash the request fails `502 mirror.integrity_failed`. The admin's hash is
the authority.

**Hash headers.** Every answer from a stored blob carries `X-OP-Mirror-SHA256` (the lower-hex
SHA-256 of the body) and, when the entry is unverified, `X-OP-Mirror-Unverified: 1`. A peer fill
or a prefill read from a peer verifies the body against the holder's `X-OP-Mirror-SHA256` and
copies its mark ([§9](#9-prefill)). An upstream `404` or `410` is a plain native `404` without the
miss-offline header (so a forwarder does not fail over to another storage server for it).

**Preset `github`:** `base_url` `https://github.com`, `mutable_paths`
`*/*/releases/latest,*/*/archive/refs/heads`, redirect hosts `objects.githubusercontent.com` and
`release-assets.githubusercontent.com`.

### 3.8 Cache listings

A storage agent that declares `mirror_cache_list` answers list requests from its transfer
document ([§11](#11-documents-reports-and-budgets)): the entries of a source whose key starts with
a prefix and sorts after a cursor (`after`), ordered by key in byte order, at most `limit`
(1 to 200, `0` = 100), whether or not the source is still served. Each entry carries `key`,
`size`, `kind` (`artifact` or `meta`), `origin` (`on_demand`, `prefill` or `sync`), `fetched_at`,
`last_access` and `unverified`. `next` is the last returned key when more entries match, else
empty; `matched` counts every entry matching the prefix, whatever the cursor. A key longer than
1024 bytes, or one that is not valid UTF-8 or holds a control character, is never listed but
counts in `matched` (a Hugging Face tree page key with a long cursor can pass 1024 bytes: it is
stored and served, not listed). A result is at most 64 KiB encoded: a longer
one is cut to its leading entries and `next` set to the last kept key. A request with an invalid
source name, or a prefix or cursor over 1024 bytes, fails `mirror.config_invalid`. A list is
answered once, from the store's index, as soon as the document carries it, and its result repeats
in every report until the request leaves the document; at most **two** results are held at a
time, and a further request stays unanswered until a held one leaves.

The gateway takes a result apart from the rest of the report: one over its bounds (more than 200
entries, a key or `next` over 1024 bytes) fails its listing with `mirror.bad_response` while the
other results are ingested, and more than two results drop the list results only. Within a
usable result, an entry the gateway cannot show (an empty or non-printable key, a negative size,
a `kind` or `origin` that is not a token `^[a-z][a-z0-9_-]{0,31}$`) is left out of the page rather
than failing it; a `kind` or `origin` the gateway does not know but that is such a token passes
through, and the portal shows an unknown origin as sent, so a newer agent does not break an older
gateway.

The key layouts a prefix names: `simple/<project>/` and `files/<project>/` for `pypi`;
`api/<kind>/<repo>…` (revision documents, tree pages with their query) and
`[datasets/]<repo>/resolve/<commit>/<path>` for `huggingface`; the decoded path for `files`;
`dists/<suite>/` (the release files, and index files under
`dists/<suite>/[<dir>/]by-hash/SHA256/<hex>`) and `pool/` for `apt`; `v2/<name>/manifests/<tag or
digest>` and `v2/<name>/blobs/<digest>` for `oci` (`<name>` as the registry names it, Docker Hub's
official images with `library/`).

### 3.9 The apt adapter

The `apt` adapter serves a Debian or Ubuntu archive as `apt-get` uses it. Its config: `base_url`
(the archive root; a missing trailing `/` is added, and the gateway refuses a comma in it, since
the setup command joins `NAME=URL` pairs with commas, [§8](#8-system-setup-mirror-setup)),
`suite_suffixes` (optional: comma-separated suffixes of the suites per codename, each `-` and a
lower-case word that may hold inner hyphens (the suite `bookworm-proposed-updates`), an empty entry standing
for the codename itself; absent means the codename only) and `components` (required,
comma-separated). A decoded request path is at most 1024 bytes of segments of `[A-Za-z0-9._+~-]`
without an empty, `.` or `..` segment, and carries no query; anything else is
`400 mirror.bad_request`. Its routes below `/<source>/`:

| Route | Behaviour |
|---|---|
| `dists/<suite>/InRelease` | Passed through byte for byte; fresh for 5 min, then refreshed; offline, or when the refresh fails, the stored copy whatever its age |
| `dists/<suite>/Release`, `dists/<suite>/Release.gpg` | The same, **refreshed as a pair**: a request for either refreshes `Release` first, then `Release.gpg`, and a stored signature fetched before its `Release` is refreshed whatever its age, so a renewed `Release` never goes out with an older signature (equal stamps are a matching pair: every signature fetch follows the `Release` read) |
| `dists/<suite>/<path>` | An index file the suite's release lists in its `SHA256` section, served from its by-hash key (below) and checked against the listed hash. A path the release does not list (an architecture or component the client added, `Contents-*` of a release without them, `Packages.zst`) is a plain `404` without an upstream request, and nothing is stored |
| `dists/<suite>/[<dir>/]by-hash/SHA256/<hex>` | The same content, when the suite's release lists a file of `<dir>` with that hash; any other hash is a plain `404` without an upstream request |
| `pool/…/<file>.deb` (also `.udeb`, `.ddeb`) | A package file a held `Packages` file lists (below), checked against its SHA-256 |
| Anything else | A plain `404` |

**The suite's release.** Index lookups read the suite's stored release **without refreshing
it**: of a stored `InRelease` and `Release` the one fetched last (`InRelease` on a tie); only when
neither is stored is one fetched (`InRelease`, then `Release`). `apt-get update` fetches the
release first, so one update has its index files checked against the release it just received.
The release is parsed for its `Acquire-By-Hash` flag and its `SHA256` section, with a cleartext
signature stripped, never verified; a release that does not parse is kept as one listing nothing.

**Index files under their by-hash key.** A listed index file `P` is stored as the artifact
`dists/<suite>/<dir of P>/by-hash/SHA256/<hex listed for P>`, fetched from the upstream by-hash URL
when the release says `Acquire-By-Hash: yes`, else from `P` (also for a by-hash request: an archive
without the flag need not publish a by-hash tree, while the listed path is what the release vouches
for). `P` changes content with every release; a by-hash key never does, so the artifact rule holds
and modern apt's by-hash requests hit the same entry. Every such answer names its store key in
**`X-OP-Mirror-Key`**, which the internal prefill endpoint records ([§9](#9-prefill)).

**The pool index.** A pool lookup walks the suites the source holds a release of (a list per
source, reused for 1 min and renewed at once when the adapter stores a release of a suite it lacks;
at most 256 suites), for each its fresher release, and for each binary `Packages` group that
release lists (`<component>/binary-<arch>/` and `<component>/debian-installer/binary-<arch>/`) the
first variant whose by-hash entry is stored, in the order `Packages.xz`, `Packages.gz`, `Packages`,
`Packages.bz2`. Such a file is parsed on first use (xz, gzip, bzip2 or plain; each stanza's
`Filename`, `SHA256` and `Size`, a stanza missing one skipped; a line over 1 MiB or more than
512 MiB decompressed fails the file, which is then kept as an empty index) and kept in memory by
the stored entry's SHA-256: **at most 500 000 stanzas over all apt sources**, the least recently
used file first out and parsed again when needed; parses run one at a time, so concurrent lookups
of one file parse it once. A `Packages` file served from its complete stored entry is parsed right
away. The size the stanza states is implied by the SHA-256 and not checked apart.

**Not listed, and cannot judge.** A pool path no held `Packages` file lists is a plain `404`
without an upstream request. When the source holds **no** `Packages` file at all, the mirror
cannot judge (the client's update may have gone to another storage server), and the `404` also
carries `X-OP-Mirror: miss-offline`, so the forwarder tries the next server. An upstream `404` or
`410` is a plain native `404` without that header.

**No signature check.** The mirror never verifies an apt signature: the release files reach
`apt-get` unchanged, and the client checks them against its own keyring (the entry's `Signed-By`);
every other file is bound to that release by hash, an index file directly and a package file
through a listed `Packages` file. `Valid-Until` stays the client's check as well
([§8](#8-system-setup-mirror-setup), [§13](#13-netbird-and-the-trust-model)).

**Target fields** (prefill only, [§9](#9-prefill)): `codename` (required, `[a-z][a-z0-9-]{1,31}`)
and `arch` (`amd64`, the default, `arm64`, `armhf`, `i386`, `ppc64el`, `riscv64` or `s390x`).

**Presets** (none has a redirect host): `ubuntu` (`https://archive.ubuntu.com/ubuntu/`, suffixes
`,-updates,-backports`, components `main,restricted,universe,multiverse`), `ubuntu-security`
(`https://security.ubuntu.com/ubuntu/`, `-security`, the same components), `debian`
(`https://deb.debian.org/debian/`, `,-updates`, `main,contrib,non-free,non-free-firmware`) and
`debian-security` (`https://security.debian.org/debian-security/`, `-security`, the same
components). Ubuntu's ports archive for other architectures is no preset ([§14](#14-limits)).

### 3.10 The oci adapter

The `oci` adapter is a read-only registry for image pulls (`docker`, containerd, podman). A
client reaches it at the root `/v2/` of the source's own forwarder port ([§5](#5-the-forwarder));
on the storage listener its paths lie below `/v1/mirror/<source>/v2/`. Its config: `base_url` (the
registry), `auth_host` (optional: the host of the token realm when it is not the base host) and
`library_prefix` (`true` maps a one-component name to `library/<name>`, Docker Hub's official
images; default `false`, at most one such source per profile). Every answer carries
`Docker-Distribution-API-Version: registry/2.0`.

| Route | Behaviour |
|---|---|
| `v2/` | `200 {}`, the API check; never a challenge |
| `v2/<name>/manifests/<tag>` | The tag's manifest: the stored copy while younger than 10 min, else refreshed; when the refresh fails for another reason than a refused pull (offline, an upstream outage, a `5xx`, an upstream `404`) the stored copy whatever its age, else the error. A refused pull is never hidden behind the stored copy: the registry's own `401` or `403`, a `Basic` challenge, a token realm that refuses the credential or lies outside the source's hosts answer as the refusal, so a revoked or mistyped pull credential shows at once. A fetched manifest is stored unchanged with its media type and **also under its digest**, so a pull by digest is a hit |
| `v2/<name>/manifests/sha256:<hex>` | A manifest by digest, verified against the digest; stored as an artifact |
| `v2/<name>/blobs/sha256:<hex>` | A blob (an image config or layer), verified against its digest; a `HEAD` of a blob that is not stored starts its download ([§3.4](#34-store-and-retention)) |
| Anything else (`tags/list`, `_catalog`, referrers, uploads) | `404 UNSUPPORTED`; a method other than `GET` and `HEAD` is `405 UNSUPPORTED` |

A name follows the distribution grammar (at most 255 bytes, else `400 NAME_INVALID`), a tag
`[A-Za-z0-9_][A-Za-z0-9._-]{0,127}` (`TAG_INVALID`), and the only digest taken is `sha256` in
lower-case hex (`DIGEST_INVALID`). A manifest the registry answers must be one of the four
manifest media types (OCI index and image manifest, Docker manifest list and image manifest v2),
at most 4 MiB, and match the registry's `Docker-Content-Digest` when it sends one; another type or
a larger body is `502 mirror.upstream_failed` and not stored, a digest mismatch
`502 mirror.integrity_failed`. A stored copy that breaks the type or size bound is removed, so the
next request fetches it again.

**`Accept`.** The mirror asks the registry with all four manifest types, and serves a stored
manifest only when the client's `Accept` allows its type: no `Accept` at all, `*/*`, `<type>/*` or
the type itself, each media range taken without its parameters (`q=` included); otherwise
`404 MANIFEST_UNKNOWN`. A manifest is answered with its stored type, `Docker-Content-Digest` and
`Content-Length`.

**Pull tokens.** The mirror fetches the registry's pull tokens itself; a client never sees a
challenge (no `WWW-Authenticate` is sent) or a redirect (the adapter never answers with a
`Location`; a registry's blob redirect to its CDN is followed by the fetcher within the
allowlist). A registry `401` with a `Bearer` challenge makes the mirror request a token from the
challenge's realm, with its `service` and the scope `repository:<name>:pull` (the challenge's own
scope is ignored: ghcr names a foreign one on `/v2/`), and repeat the request once with it. **The
realm rule:** the realm must be `https` without userinfo or fragment, and its host and port (a
default `:443` dropped) must equal the source's base host or its `auth_host`; a redirect host is
never a realm. Any other realm is `502 mirror.host_not_allowed`: nothing is requested, the
credential is not read, and the refusal is logged once per source and realm host. The realm request
follows no redirect; its answer is at most 64 KiB, and its token (`token`, else `access_token`) 1
to 8192 printable ASCII bytes. A realm answering `401` or `403` gives the client
`401 UNAUTHORIZED`. Concurrent fetches for one source and repository share one request (bounded at
60 s). A token is cached per source and repository until its issue time plus `min(expires_in,
3600 s)` less 10 s (an absent `expires_in` or one under 60 s counts as 60 s), at most 1024 tokens,
the soonest-expiring evicted first. A learned challenge is kept per source, so a later request for
another repository fetches its token before it asks. A `Basic` challenge is not supported
(`401 UNAUTHORIZED`).

**The credential.** A source's `credential_env` value, `user:token`, is sent as
`Authorization: Basic` **to the token realm only**; a value without `:` sends nothing and warns
once per variable. Requests to the registry carry only the pull token, requests to a redirect host
nothing.

**OCI errors.** Every error answer is the registry error body
`{"errors":[{"code", "message", "detail":{"mirror_code"}}]}` with a fixed message per code, never
the registry's text. A registry `401` is `401 UNAUTHORIZED`, a `403` `403 DENIED`, a `404`
`404 MANIFEST_UNKNOWN` or `404 BLOB_UNKNOWN` by route (never `NAME_UNKNOWN`: the registry's body is
never read). A miss while effective internet is off is that route's `404` code with
`X-OP-Mirror: miss-offline` and `detail.mirror_code` `mirror.miss_offline`. Every other failure
answers the status of its mirror code ([§3.3](#33-the-upstream-fetcher-no-open-proxy)) with
`UNKNOWN` and the code in `detail.mirror_code`, the field a prefill run reads; the same applies to
a `401`, `403` or `404` from a redirect host, which is not the registry's own answer.

**Target field** (prefill only, [§9](#9-prefill)): `oci_platform`, `os/architecture[/variant]`
(`[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?`, default `linux/amd64`).

**Presets**, with the blob redirect hosts observed for each registry: `dockerhub`
(`https://registry-1.docker.io`, `auth_host` `auth.docker.io`, `library_prefix` `true`, redirect
hosts `production.cloudfront.docker.com` and
`docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com`, the latter listed
by Docker for its CDN and included so a CDN switch does not break pulls), `ghcr` (`https://ghcr.io`,
`auth_host` `ghcr.io`, redirect host `pkg-containers.githubusercontent.com`) and `nvcr`
(`https://nvcr.io`, `auth_host` `nvcr.io`, redirect host `layers.nvcr.io`). No preset needs a
wildcard.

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
the document marks `tls:false`), adding the read key and `X-OP-Mirror-Base:
http://<Host>/<source>/` (always its own value; a client's header never passes), so an adapter
builds absolute links that resolve through the forwarder again ([§3.6](#36-the-huggingface-adapter)).
The read key never reaches a program: it is neither in a file nor in an environment variable,
and a `Location` under `/v1/mirror/` is rewritten back to the forwarder's path.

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
  endpoint, or an OCI port that cannot serve, below). A source the gateway sends with
  `endpoints: []` has no network path at all and is down; the portal shows
  `mirror.no_network_path` for it.

**OCI ports.** A registry client addresses a host and port, not a path prefix, so an agent that
declares `mirror_oci_ports` gives every `oci` source of its document that carries a
`port_offset` ([§11](#11-documents-reports-and-budgets)) a listener of its own on
`mirror_client_oci_base_port` (default `7481`) plus the offset: on `127.0.0.1`, and with container
access also on the `docker0` address with the same peer filter. It serves only `/v2` and the paths
below it (a `.`, `..` or empty inner segment is refused), forwarding `/v2/<rest>` to
`/v1/mirror/<source>/v2/<rest>` with the same `Host` rule, methods, headers, failover, key handling
and status bookkeeping as the main port; anything else is `404 mirror.source_unknown`. **A port is
usable** when it lies within `1024`..`65535`, is not `mirror_client_port` and is not an earlier
source's of the document (in document order). A source whose port breaks that rule, or whose
loopback listener (with container access, also its `docker0` listener) could not be bound (the
bind is retried every 30 s), is `down` with `code: mirror.port_unavailable`; otherwise its status
row carries its `port`. When ports move, every listener whose port changed is closed before any
is bound, so two sources that swap ports both listen again at once. The block also
reports `oci_base_port`. A base port equal to `mirror_client_port` is not a startup error (an agent
that uses no OCI source must not fail on it); the source that lands on the client port is down.
The listeners speak plain HTTP: Docker treats a registry on `127.0.0.0/8` as insecure by default,
and a container that pulls through the `docker0` address needs that address in
`insecure-registries` ([§8](#8-system-setup-mirror-setup)). The `apt` sources need no port of their
own: apt reaches them on the main port below `/<source>/`.

## 6. Client configuration

The agent derives the configuration from the profile's sources, all pointing at the forwarder:
its pypi sources (primary first, then the extras in profile order), and for `huggingface` and
`files` one source each, the type's primary (else its first source of the type).

- **apt and oci write no client file and set no environment** ([ADR-142](../09-architecture-decisions.md#adr-142--apt-and-oci-join-the-storage-mirror-apt-index-files-are-verified-against-the-stored-release-and-kept-under-their-by-hash-key-pool-files-against-a-bounded-index-of-the-held-packages-files-each-oci-source-gets-its-own-forwarder-port-from-a-gateway-assigned-offset-and-the-mirror-fetches-registry-pull-tokens-itself)):
  neither has a primary source (a profile holds several apt sources, each for its own archive,
  and every oci source has its own port), so one `OP_MIRROR_APT_URL` or `OP_MIRROR_OCI_URL` would
  be arbitrary. apt reaches its sources through the system setup's sources file, Docker through
  `registry-mirrors` for Docker Hub, and any other pull through the rewritten image reference
  `127.0.0.1:<port>/<image>` the portal shows ([§8](#8-system-setup-mirror-setup),
  [§12](#12-rights-and-the-portal)).
- **Files** (native, Linux and macOS): `$HOME/.config/pip/pip.conf` and
  `$HOME/.config/uv/uv.toml` of the agent's account. Every file the agent or `mirror-setup`
  writes starts with the marker line
  `# Managed by op-ai-server-agent (mirror). Remove this line to take ownership.` A file whose
  first line is anything else belongs to the user and is never written or removed (state
  `user_owned`). A profile without a pypi source removes the files the agent owns; without a
  mirror section at all (no profile) the forwarder stops listening, the owned files are removed
  and the environment is cleared. The `huggingface` and `files` types write no file; they reach
  programs through the environment.
- **Environment** for install scripts, the install helper and runtime children, in this order:
  `OP_MIRROR_URL` (the forwarder root), `OP_MIRROR_PYPI_URL`, `OP_MIRROR_PIP_INDEX_URL`,
  `OP_MIRROR_CA_FILE` (always empty: the forwarder speaks plain HTTP on loopback), `PIP_INDEX_URL`,
  `PIP_EXTRA_INDEX_URL`, `UV_DEFAULT_INDEX`, `UV_INDEX`, `UV_INDEX_STRATEGY=unsafe-best-match`
  (the pypi names; without a pypi source only `OP_MIRROR_URL` and `OP_MIRROR_CA_FILE`), then
  `OP_MIRROR_HUGGINGFACE_URL` (the Hugging Face source's root, `…/<source>/`),
  `OP_MIRROR_FILES_URL` (the files source's root), `HF_ENDPOINT` (the Hugging Face root without
  the trailing slash) and `HF_HUB_DISABLE_XET=1`, each only when the profile has such a source.
  An install script always gets `OP_MIRROR_PIP_INDEX_URL` and `OP_MIRROR_CA_FILE`, empty without a
  mirror. For a runtime child these are defaults: a name the spec's own environment sets wins.
  Every consumer accepts only these names; `OP_MIRROR_CA_FILE` only empty and
  `HF_HUB_DISABLE_XET` only `1`.
- **WSL helper levels.** A distro's entries go through its install helper, which refuses names it
  does not know: a helper that lists `mirror_env_hf` gets every name above, one that lists only
  `mirror_env` gets the pypi names alone (install scripts and runtime starts in that distro then
  have no Hugging Face or files variables), and one without `mirror_env` gets none
  ([§7](#7-wsl-distros)).
- Source names follow `^[a-z0-9][a-z0-9-]{0,31}$`; `v1`, `r` and `files` are reserved (so the
  files preset is named `github` and the Hugging Face preset `hf`).
- **Windows:** the native agent writes no pip or uv file (they read `%APPDATA%` there); its
  WSL distros are configured as in [§7](#7-wsl-distros).

- **Containers** started by the operator get no automatic environment. With container access
  on and the bridge listener bound, the agent reports `container_env`: the same environment the
  host gets (the list above, made by the same function), with the forwarder at the `docker0`
  address instead of `127.0.0.1`, so a container resolves exactly as the host does: the
  primary, the extras, `UV_INDEX_STRATEGY` and the Hugging Face and files variables. The portal
  prints it as an env file (one `NAME=value` per line) to pass with `docker run --env-file`. An
  entry over 32 KiB leaves it out; the gateway keeps at most 16 entries of `NAME=value` without
  control characters.

The `mirror_client` block reports per target (`native`, `wsl:<distro>`) a config state
(`current`, `user_owned`, `helper_outdated`, `pending`, `failed`) with each file's state
(`written`, `unchanged`, `user_owned`, `removed`), and a `mirror-setup` row read from
`/etc/op-ai-mirror/state.json`: the state (`absent`, `current`, `outdated`, `unknown`) and the
optional `mirror-setup` **flags** the target's binary supports (`hf`, `no-pypi`, `apt`, `oci`,
`docker`; the native binary all of them, a distro's helper `hf` and `no-pypi` only when it lists
`mirror_env_hf`, and `apt`, `oci` and `docker` only when it lists `mirror_setup_apt_oci`).
**`outdated`** means the state is marked `incomplete` (a `mirror-setup` run failed or was killed
part way, [§8](#8-system-setup-mirror-setup)), whatever else it records; or what `mirror-setup`
recorded no longer matches the client's document, which the portal's command would change: another
port; with a mirror section, another container access; when the system tools were set up, another
pypi primary or other extras (in order), or, for a target whose binary supports `hf`, another
Hugging Face source, since the system files name the sources; and, for a target whose binary
supports the flag, other `apt` sources (names and their `base_url`, in profile order, compared as
given), other OCI ports (names and ports, in profile order) or another Docker Hub source. The OCI
ports compared are those of **the static port rule**: within `1024`..`65535`, not the client port,
not an earlier source's; whether a port could be bound is ignored, since the portal's command names
the ports by the same rule and a port that failed to bind could otherwise never become current (the
source's own row shows `mirror.port_unavailable`). An absent recorded list reads as empty. The
state may be of version 1, 2 or 3 ([§8](#8-system-setup-mirror-setup)); anything else is `unknown`.
The status is computed against the current document on every report, for the WSL rows too (from the
setup state of the last pass), so a profile change shows at once. The portal highlights an outdated
target and asks to run its command again.

## 7. WSL distros

A Windows AI server's WSL distros (the ones its `install_wsl_roots` name; a runtime-only distro
gets no mirror configuration or environment) are configured through the install helper
([Storage Servers §20.4](storage-servers.md#204-wsl-install-targets)): `install-helper version`
lists the features `mirror_env`, `mirror_config`, `mirror_env_hf` and `mirror_setup_apt_oci`, and
`install-helper mirror-config` writes the pip and uv files under the running user's `$HOME` in
the distro, or removes the owned ones
([Agent runtime §3.8](agent-runtime-manager.md#mirror-configuration-in-a-distro)). The entries
use `127.0.0.1` and rely on WSL's mirrored networking. The forwarder runs its own WSL pass every
minute and addresses only distros that `wsl.exe --list --running` shows: **the mirror never
starts the WSL VM**; a stopped distro is configured at the first pass after it starts. Each
helper call is bounded at 30 s. A helper without `mirror_env` and `mirror_config` gives the state
`helper_outdated` and that distro no mirror environment; a helper without `mirror_env_hf` gives
it the pypi names only and its setup row no `hf`/`no-pypi` flags, and one without
`mirror_setup_apt_oci` no `apt`/`oci`/`docker` flags, so the portal's command for it has no such
part and its status does not compare one ([§6](#6-client-configuration)).

## 8. System setup (`mirror-setup`)

The agent never writes system files. For the system-wide tools, apt and the Docker daemon the
portal shows, per Linux target the agent reports (`native`, or `wsl:<distro>` with the helper
binary inside the distro), a command to run once:

```
sudo <agent binary> mirror-setup --port 7480 --system-tools --pypi pypi [--pypi-extra pytorch-cu128] [--hf hf] \
  [--apt 'ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/'] \
  [--oci 'dockerhub=7481,ghcr=7482'] [--docker dockerhub] [--containers]
sudo <agent binary> mirror-setup --port 7480 --system-tools --no-pypi --hf hf
sudo <agent binary> mirror-setup --port 7480 --apt 'debian=https://deb.debian.org/debian/'
```

The binary path comes from the AI server's report (it must be absolute, and is single-quoted
unless it is plainly safe). The portal builds the flags from the profile and the flags the
target's binary supports, in this order:

- the **system tools**: `--system-tools` with `--pypi` and the extras when the profile has a pypi
  source, else `--no-pypi` (only for a binary that supports it: one without would apply its
  `--pypi` default); `--hf` with the profile's Hugging Face primary (else its first Hugging Face
  source, the forwarder's choice) when the binary supports `hf`. Without a pypi source and without
  a usable Hugging Face source this part is left out;
- **`--apt`** with every apt source of the profile whose stored config is readable as `NAME=URL`
  (the source's `base_url` as configured, the agent's setup status compares it as given), in
  profile order, the whole value quoted, when the binary supports `apt`;
- **`--oci`** with every oci source whose port is usable by the static rule ([§5](#5-the-forwarder):
  the AI server's `oci_base_port` plus the source's offset, within `1024`..`65535`, not the client
  port, not an earlier source's) as `NAME=PORT`, in profile order, when the binary supports `oci`
  and the agent declares `mirror_oci_ports` (without it no source has a port); and **`--docker`**
  with the first of those whose `library_prefix` is `true`, when the binary supports `docker`;
- `--containers` with container access.

A target gets a command only when at least one of the system tools, `--apt` and `--oci` applies.
The answer marks a command that carries `--apt` with **`apt_toggles`**: the portal then offers
two toggles that only append `--exclusive` and `--apt-ignore-valid-until` to the printed command
(not persisted, the second with a warning), and one that carries `--docker` with
**`docker_restart`**, for the restart hint ([§12](#12-rights-and-the-portal)). `mirror-setup` runs
on Linux only, as root only, and never contacts the network.

| Flag | Meaning |
|---|---|
| `--port N` | The forwarder's port (default 7480, `1024`..`65535`) |
| `--system-tools` | Write `/etc/pip.conf` and `/etc/uv/uv.toml` pointing at the forwarder (not with `--no-pypi`), and with `--hf` the `/etc/environment` block |
| `--pypi NAME` | The primary pypi source (default `pypi`) |
| `--pypi-extra A,B` | Extra pypi sources in order |
| `--no-pypi` | Set up no pypi source: no `pip.conf`, no `uv.toml`; cannot be combined with `--pypi` or `--pypi-extra` |
| `--hf NAME` | The profile's Hugging Face source: with `--system-tools`, `HF_ENDPOINT` and `HF_HUB_DISABLE_XET` in `/etc/environment` |
| `--apt NAME=URL[,NAME=URL]` | The profile's apt sources and the upstream URL of each (`http` or `https` with a host, no credentials; the messages never show a URL); repeatable, at most 16 sources, names unique. Every host apt entry for a URL gets a mirror twin in `/etc/apt/sources.list.d/op-ai-mirror.sources` |
| `--exclusive` | With `--apt`: disable the matched host entries in place |
| `--apt-ignore-valid-until` | With `--apt`: `Check-Valid-Until: no` on the twins |
| `--oci NAME=PORT[,NAME=PORT]` | The profile's oci sources and the forwarder port of each (`1024`..`65535`, distinct, not `--port`); repeatable, at most 16 sources. Recorded for the setup status; with `--containers`, each port on the `docker0` IPv4 address goes into `insecure-registries` |
| `--docker NAME` | The `--oci` source that is Docker Hub's: `http://127.0.0.1:<its port>` is prepended to `registry-mirrors` in `/etc/docker/daemon.json`; needs `--oci` naming it |
| `--containers` | Record container access (needs `docker0`: "docker0 not found; is Docker installed?"); with `--oci` also its IPv4 address ("docker0 has no IPv4 address; is Docker running?"), and then recorded only when its `insecure-registries` entries were set up (not when `daemon.json` is left unchanged, see below) |
| `--remove` | Undo everything recorded; takes no other flag |

Usage errors exit 2, other failures 1.

**The contract:**

- Every run first restores what the previous run recorded, then applies the new flags (the system
  tools, then apt, then `daemon.json`), so a rerun with other flags never stacks changes. What the
  restore would refuse is checked **before it changes anything**: a recorded `daemon.json` change
  whose file is now unreadable, larger than 1 MiB or no longer a JSON object fails the run with
  every file and the state as they were (the message names the file and says that nothing was
  changed). **A state marked `incomplete`** describes a setup the host does not fully have, and the
  client's setup status reads it as `outdated`, never `current` ([§6](#6-client-configuration)).
  Every state written while a run is under way carries the marker: once the up-front checks pass,
  the restore journals the previous state with it **before its first change**, so a run killed part
  way reads outdated; a restore that fails part way (an I/O error: a full disk, a read-only
  remount) keeps the entries it could not undo in the state, still marked, and applies nothing; and
  every journal write of the apply carries it, as does the final state of an apply that failed.
  Only the final state of a successful apply goes without it. An older agent ignores the field, so
  it needs no new state version.
- The state lives in `/etc/op-ai-mirror/state.json` (mode 0644 in a 0755 directory): port, flags,
  sources (the pypi primary and extras, the Hugging Face source, the `--apt` list as given with the
  files `--exclusive` edited, the `--oci` list, the `--docker` source), each written file with its
  backup, the `/etc/environment` change, the `daemon.json` change, and the directories it created.
  Each change is journaled in the state **before** it is made, so an interrupted run is undone by
  the next. **The state version** is 3 when the state records apt, OCI ports, a Docker source or a
  `daemon.json` change, else 2 when it records the `/etc/environment` block, else 1. This agent
  (and the client's setup status) reads all three; an older agent refuses a version it does not
  know ("not a setup state of this agent") instead of restoring only part of it. An agent before
  0.32.1 also refuses a state whose `created_dirs` lists `/etc/docker` ("names a directory
  mirror-setup does not manage"): to downgrade on such a host, first run `mirror-setup --remove`
  with the current agent. A state is validated before anything is restored: a file, backup,
  directory, apt file or Docker entry it names that `mirror-setup` could not have written refuses
  the run. The recorded sources are what the client's setup status compares with the profile
  ([§6](#6-client-configuration)).
- An existing file the operator owns (or a link) is **moved to a backup** in
  `/etc/op-ai-mirror/backup/` (0700) before the managed file is written; while an earlier backup
  is kept, the next one is numbered `.1` to `.99`. A takeover over an earlier takeover leaves the
  older backup unreferenced in that directory.
- Directories it creates (`/etc/uv`, `/etc/apt/sources.list.d`, `/etc/docker`) are made
  world-readable (0755) regardless of the umask, and a parent that other users cannot search is
  reported as a warning (not for apt, which reads its sources as root). A symlinked `/etc/uv` that
  points to a directory is followed; links are refused only inside `/etc/op-ai-mirror`.
- **`/etc/environment`** (with `--hf` and `--system-tools`) gets a marked block appended, every
  other line kept byte for byte:

  ```
  # BEGIN op-ai-server-agent mirror
  HF_ENDPOINT=http://127.0.0.1:7480/hf
  HF_HUB_DISABLE_XET=1
  # END op-ai-server-agent mirror
  ```

  The file is left untouched, with a warning, when it is a symlink or not a regular file, when
  one marker line of the block is missing, or when a line of the operator's own sets
  `HF_ENDPOINT` or `HF_HUB_DISABLE_XET` (with or without `export`). Otherwise the change is
  journaled first (whether the file was created, whether a final newline had to be added before
  the block), then a copy of the file is made in the backup directory (`environment`, numbered
  when an earlier one is kept), then the file is replaced atomically (a temporary file in `/etc`,
  fsynced and renamed) keeping its mode, owner and group (a new file is 0644, root).
- **apt twins** (with `--apt`). The host entries are read from `/etc/apt/sources.list` and the
  files of `/etc/apt/sources.list.d` that apt reads (a `.list` or `.sources` name of letters,
  digits, `_`, `-`, `:` and `.`, not starting with `.`), in name order, without `mirror-setup`'s
  own file; an unreadable file is skipped with a warning, and a symlinked one is read but never
  edited. Recognised are one-line entries `deb [options] URI suite [components…]` (the options
  `arch=`, `signed-by=` and `trusted=` are read) in `.list` files and `sources.list`, and deb822
  stanzas in `.sources` files whose `Types` names `deb`, whose `Enabled` is not false, whose
  `URIs` are all `http` or `https` and that have `Suites` (a paragraph with a field given twice is
  not recognised). `deb-src` entries, `cdrom:`, `file:` and `mirror+` URIs never match. An entry
  matches an `--apt` source when one of its URIs names the source's URL: the same host (lower
  case, default ports dropped) and path (trailing `/` trimmed), the scheme ignored. Each match,
  in source and file order, gets a twin stanza (identical stanzas once), written as a managed
  file:

  ```
  # Managed by op-ai-server-agent (mirror). Remove this line to take ownership.

  Types: deb
  URIs: http://127.0.0.1:7480/ubuntu/
  Suites: noble noble-updates noble-backports
  Components: main restricted universe multiverse
  Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
  ```

  `Components`, `Signed-By` (verbatim, an inline key included), `Architectures` and `Trusted` are
  copied from the original when it has them (without its architectures apt would fetch indexes
  the original never asked for and fail offline), and `--apt-ignore-valid-until` adds
  `Check-Valid-Until: no`. A source without a matching entry is reported and skipped (it stays in
  the recorded list); without any match no file is written. Originals that apt sees as two
  sources but that share one twin URI (an `http` and an `https` URL of one repository, or a
  default port spelled out) must not differ in `Signed-By` or `Trusted` for a common suite, as
  apt refuses its whole configuration on such a conflict: the later entry is reported and
  skipped (no twin, never disabled). A run that wrote the file ends with
  "apt: run apt-get update".
- **`--exclusive`** disables the matched originals in place: a one-line entry gets the prefix
  `# op-ai-server-agent mirror disabled: `, a deb822 stanza the two lines
  `# op-ai-server-agent mirror: disabled by mirror-setup --exclusive` and `Enabled: no` appended.
  A stanza is left enabled, with a warning, when it has an `Enabled` field of its own, when its
  `Types` also names `deb-src` (the twin carries `deb` only, so disabling it would drop the source
  packages the mirror does not serve), or when one of its URIs is not the URL of any `--apt`
  source (disabling it would also drop a repository the mirror does not serve). Each edited file
  is journaled with its backup name in the state, copied to the backup directory and replaced
  atomically keeping its mode and owner; a file that changed after it was read is left alone (its
  journal entry and copy go again). A state may name only
  `/etc/apt/sources.list` and `/etc/apt/sources.list.d/<name>.list` or `.sources` (a name apt
  reads: letters, digits, `_`, `-`, `:` and `.`, not starting with `.`) as edited files.
  The restore removes exactly those markers, keeping every other line byte for byte, and deletes
  the copy; the copy is kept when no marker was found and the file differs from it. It re-enables
  the originals **before** it removes `op-ai-mirror.sources`, and keeps that file (with its record)
  while any original is still disabled, so a failed re-enable (a full disk, a read-only remount)
  leaves apt with the mirror's entries instead of none.
- **`daemon.json`** (with `--docker`, and with `--containers` and `--oci`): the Docker Hub mirror
  `http://127.0.0.1:<port>` is **prepended** to `registry-mirrors` (the operator's entries stay,
  after it) and `<docker0 address>:<port>` of every `--oci` source appended to
  `insecure-registries`; an entry already there is not added again, and only the strings actually
  added and the keys created are recorded. A missing `/etc/docker` is created (0755, recorded with
  the directories the run created and removed again when empty) when `docker0` shows that Docker is
  installed, since `dockerd` does not need the directory and the setup could otherwise never
  converge; but not when Docker is the snap package (`/snap/docker` exists), which reads
  `/var/snap/docker/current/config/daemon.json`, so a file in `/etc/docker` would make the setup
  read current while Docker ignores it. The file is left untouched, with a warning, when
  `/etc/docker` does not exist and there is no `docker0` ("Docker not installed") or Docker is the
  snap package, when `/etc/docker` is not a directory, or when `daemon.json` is a link, not a
  regular file, unreadable, larger than 1 MiB, not a JSON object, or holds one of the two keys as
  anything but an array of strings; the state then records no `--docker` source and, when
  `--containers` with `--oci` asked for `insecure-registries` entries, no container access, so the
  setup status reads outdated (not current) until a run can configure Docker. Otherwise the change
  is journaled first, then a copy goes to the backup directory, then the file is replaced
  atomically keeping its mode and owner (a new file is 0644), every other key's value kept, with
  the keys sorted and indented by two spaces. A file that changed after it was read (or appeared
  before it was created) is left alone the same way: the record and the copy go again, and the
  state records neither the `--docker` source nor that container access. A rerun that asks for
  exactly the recorded entries while the file still holds them leaves file and record as they are,
  so an operator's reordering of `registry-mirrors` stays and no restart is asked for. A
  `daemon.json` that is no longer a JSON object when the restore comes fails the run before the
  restore changes any file (the apt files, the system files, the `/etc/environment` block and the
  state stay as they are) and keeps the record, so the run after the operator repaired it removes
  the entries. The restore removes exactly the added strings (a key it created and left empty goes,
  and a file it created goes when nothing else is left in it); when the copy holds the same JSON
  object, the copy's bytes come back, the operator's formatting with them, and the copy is kept
  when no added string was found and the file differs from it. **`mirror-setup` never restarts
  Docker:** when a run changed `daemon.json`'s JSON object it prints "docker: restart the Docker
  daemon to use the mirror (for example systemctl restart docker)" (after a removal: "to stop using
  the mirror"); a restart stops the running containers. The `--oci` list itself changes no file
  without `--docker` or `--containers`: other registries are pulled by their rewritten reference
  `127.0.0.1:<port>/<image>`.
- **`--remove` restores** each backup to its path; keeps a file the operator took over (the
  marker line removed), together with its backup; removes a directory only if it created it and
  it is still an empty real directory, never an operator's link or file that replaced it; deletes
  exactly the `/etc/environment` block (and the newline it added when the block was last, and the
  file when it created it and nothing else is left), then the copy, which is kept when no block
  was found and the file differs from it; restores the apt files and `daemon.json` as above; then
  removes the state.

## 9. Prefill

A profile's prefill list holds entries `{type, spec}` (at most 500, 4 KiB per stored spec,
256 KiB in all), each of one of the profile's source types. The spec forms:

| Type | Spec | Rules |
|---|---|---|
| `pypi` | One requirement line, such as `vllm==0.11.0` | Only plain name-based requirements (no URL, path, option or second line) |
| `huggingface` | `{"repo":"<id>","repo_type":"model","revision":"main","include":["*.json","*.safetensors"],"exclude":[]}` | `repo` a repo id ([§3.6](#36-the-huggingface-adapter)); `repo_type` `model` (default) or `dataset`; `revision` default `main`; 1 to 32 `include` and at most 32 `exclude` patterns of 1 to 200 bytes of printable text without a comma (the portal edits each list as one comma-separated field, so a comma would split a pattern; Hugging Face's fnmatch has no brace syntax; the agent accepts a superset) |
| `files` | `{"url":"https://github.com/<owner>/<repo>/releases/download/<tag>/<file>","sha256":"<64 hex>"}` | `url` absolute `https` without userinfo, query or fragment, at most 2048 bytes, naming a file (no empty, `.` or `..` segment, no `?`), and **below the `base_url` of one of the profile's `files` sources**; `sha256` optional, stored lower-case |
| `apt` | One package name, optionally pinned, such as `curl` or `libc6=2.39-0ubuntu8` | `^[a-z0-9][a-z0-9+.-]+(=[0-9][A-Za-z0-9.+~:-]{0,127})?$`, at most 200 bytes: no option, release or architecture qualifier, never starting with `-`; fetched with its dependencies from the profile's apt sources |
| `oci` | One image reference `[registry/]name[:tag\|@sha256:<hex>]`, such as `nvcr.io/nvidia/k8s-device-plugin:v0.17.0` | Docker's reference grammar: the first component is the registry when it holds a `.` or `:`, is `localhost` or has an upper-case letter (it is lower-cased); no tag means `latest`; a tag together with a digest, or another digest algorithm, is refused. The registry must be **covered**: `docker.io`, `index.docker.io`, `registry-1.docker.io` or none need a profile `oci` source with `library_prefix` `true`, any other registry one whose `base_url` host equals it (lower case, without `:443`) |

The gateway stores the `huggingface` and `files` specs in canonical form: compact JSON, every key
in the order above (defaults filled in, `exclude` always present, `sha256` only when given), so a
formatted object is accepted; the canonical spec must fit 4 KiB, and a raw spec longer than the
whole list's bound is refused before it is parsed. Keys must be spelled exactly. The rules are
the agent's own, so a spec the agent would refuse is refused when the list is saved
(`400 mirror.config_invalid` naming the entry; an uncovered one as "no files source of the
profile covers the URL", or "no oci source … covers the registry"). A change to a `files` or
`oci` source's config rechecks the profiles holding it, so an entry is never left uncovered. The
`apt` and `oci` specs are stored as given. The portal edits these entries as
fields.

`POST .../profiles/{id}/prefill-runs` starts a run (`409 mirror.prefill_running` while the
profile has an active one, `400 mirror.config_invalid` for an empty list). A change of what the
profile prefills supersedes the active run (`mirror.prefill_superseded`) and, while the list
holds entries, starts a run named after the change: `list_changed` (the entries or their order),
else `target_changed` (the target), else `sources_changed` (the profile's sources, their order or
the primary). A run therefore always resolves the profile as it is: its document is built from
the profile's current target and sources, and any change of them is a new run.

**Resolver choice.** Eligible are storage servers with the storage role that declare
`mirror_serve`, have effective internet, report every entry type (with its tool usable, for a type
that names one: `uv` an absolute path to a file, `apt-get` the same on a Debian-family host only),
serve at least one of the profile's sources and reach the others; the one serving
the most sources wins, then the lowest id. None is `409 mirror.no_resolver` for a manual start; a
run started by a profile change is recorded as failed with that code.

**The run on the resolver.** The agent opens an internal endpoint per run: plain HTTP on
`127.0.0.1:0`, every path below `/r/<32-byte hex token>/<source>/`. Sources it serves itself are
read from its own mirror with origin prefill; the others are proxied to the servers serving them
with its peer key and the client's `Accept`, `Range`, `If-Range`, `If-None-Match`,
`If-Modified-Since` and `X-OP-Mirror-Expect-SHA256`, with the same 30 s failover; a run source no
reachable server serves answers `502 mirror.upstream_failed`. Each answer names its holder in
`X-OP-Mirror-Holder` (empty: the resolver itself). The run document carries each source's
`config`, so the resolver matches a files URL to a source it does not serve itself. Per entry:

- **`pypi`:** one `uv pip compile` against the profile's target, the indexes passed in uv's
  environment (not on the command line) and `--no-python-downloads`; then the wheels of every pin
  that match the target, from the first profile source that lists a matching one.
- **`huggingface`:** from the type's primary source (else its first): the revision document (its
  commit), the recursive listing at that commit page by page (a next page followed only within
  the same listing on the endpoint, at most 1000 pages, never back to a page already read), then
  every listed file that an `include` pattern and no `exclude` pattern matches, each once, in
  listing order. The patterns match as `huggingface_hub`'s `fnmatch` does (`*` also crosses `/`;
  a pattern ending in `/` matches everything below). The entry reports the revision document (for
  a revision without `/`), every listing page read (under the store key of the URL followed) and
  every file stored, and progress after each file; every file is tried, and the entry fails with
  the first failure's code.
- **`files`:** one `GET` below the `files` source whose `base_url` is the longest prefix of the
  URL, with the spec's hash in `X-OP-Mirror-Expect-SHA256`; it reports the decoded path.
- **`apt`:** `apt-get` against the endpoint, on a Debian-family resolver only. The run's first apt
  entry writes a private tree (a 0700 directory below the temporary directory, removed when the
  run ends): an `apt.conf` that `apt-get` reads through `APT_CONFIG` and that points every `Dir::`
  below the tree (so the host's apt configuration, sources, state and lock are never used), names
  the target architecture only, `Acquire::Languages "en"` (the clients' default `Translation-en`),
  no proxy, no retries, `APT::Update::Error-Mode "any"` (an index that fails fails the update) and
  `APT::Cmd::Pattern-Only "true"` (a spec that names no package fails instead of being read as a
  regular expression that downloads every package it matches), as root `APT::Sandbox::User "root"`
  (the sandbox user could not write the tree), and enables the optional index targets a stock
  Ubuntu client requests besides `Packages` and `Translation` (command-not-found's
  `cnf/Commands-<arch>` and AppStream's `dep11/Components-<arch>.yml`, `icons-48x48` and
  `icons-64x64`, as Ubuntu's own packages define them), so an offline client's `apt-get update`
  finds them; a `sources.list` with one
  `deb [trusted=yes arch=<arch>] <endpoint>/r/<token>/<source>/ <suite> <components>` line per
  suite (the target's codename plus each suffix) of every apt source of the run; and an empty dpkg status. The run token is only in
  these files and loopback URLs, never on a command line; `apt-get` gets the environment
  `APT_CONFIG`, a `PATH` of the system directories, `LC_ALL=C` and `HOME` (the tree) only. Then
  one `apt-get -q update` for the run and one `apt-get -q install --download-only -y <spec>` per
  entry, each bounded at 30 min. A failed update fails every apt entry of the run. A tool's
  buffered output is bounded (stdout 16 MiB, a larger one fails the call; the first 64 KiB of
  stderr). The path runs unprivileged: the opt-in test `TestRealAptPrefill` (`OP_TEST_REAL_APT=1`,
  Linux, a non-root user, internet access) drives the system `apt-get` against the real Debian
  archive.
- **`oci`:** from the source the reference selects (Docker Hub's spellings: the first `oci` source
  with `library_prefix` `true`, the name mapped to `library/<name>` when it has one component; any
  other registry: the first source whose base host equals it), the manifest of the tag or digest,
  asked with the manifest media types; for an index, the first entry for the target's
  `oci_platform` (operating system and architecture, and the variant when the target names one;
  attestation entries and `unknown` platforms skipped; none is `mirror.prefill_no_platform`) and
  that manifest by digest; then the image config and every layer blob, each once. Every blob is
  tried, and the entry fails with the first failure's code. It reports each manifest under its
  digest key (`v2/<name>/manifests/sha256:<hex>`, never the tag) and every blob stored.

**The internal endpoint's records.** `apt-get`'s fetches are not seen by the runner, so the
endpoint records every `GET` it answered `200` with its whole body (the source, the holder, and
the key from the answer's `X-OP-Mirror-Key` when it is 1 to 1024 printable bytes without a `..`
segment, else the decoded path below the source), each once, in request order, at most 20 000 per
run. After each `apt-get` call the run reports the new records of its apt sources, per source and
holder, and publishes progress; reading the records first waits (at most 10 s) for the endpoint's
requests in flight, so every answer the tool received is in. A run's records, like any reported
artifacts, count against the 512 KiB bound.

Endpoint answers map to entry codes: a `404` with `X-OP-Mirror: miss-offline` is
`mirror.upstream_failed` (not a missing item), another `404` `mirror.prefill_not_found`, a `401`
or `403` `mirror.prefill_access_denied` (a gated or private repository), the endpoint's
`409 mirror.mutable_path` and `502 mirror.integrity_failed` keep their codes, anything else is
`mirror.upstream_failed`. All entry codes: `mirror.prefill_no_wheel`,
`mirror.prefill_resolve_failed`, `mirror.prefill_tool_missing`, `mirror.prefill_type_unsupported`,
`mirror.prefill_spec_invalid`, `mirror.prefill_no_source` (no source of the profile serves the
entry), `mirror.prefill_not_found`, `mirror.prefill_access_denied`, `mirror.prefill_no_match` (no
listed file matches the patterns), `mirror.prefill_host_unsupported` (an apt entry on a resolver
that is not a Debian-family host), `mirror.prefill_no_platform` (an image index without a manifest
for the target platform), `mirror.mutable_path`, `mirror.integrity_failed`,
`mirror.upstream_failed`; an `apt-get` failure, timeout included, is
`mirror.prefill_resolve_failed`. An endpoint answer's code is read from the mirror's error body
`{"code"}` or from an OCI error body's `errors[0].detail.mirror_code`. Messages are fixed texts,
never tool output or upstream text; `apt-get` output is logged at debug only, with the run token
removed (also from the list file names `apt-get` derives from the URL). Bounds:
uv and each `apt-get` call 30 min, response header 120 s, idle 2 min, a project page or metadata document at most 64 MiB. A run
fails only when it was cancelled, every entry failed, or it is too large.

**Fills.** The resolver reports the artifacts per source and holder. The gateway then gives
every other storage server serving a profile source a fill: **one holder per fill**, the holder
of the largest group. The filling agent takes each path through the source's adapter from the
holder (with its peer key), else from upstream when it is online. The adapter's own metadata
reads go to the holder too, so a fill checks a `pypi` artifact against the **holder's** project
page (which replaces the local one) and a Hugging Face file against the holder's tree page, and a
`files` file against the holder's `X-OP-Mirror-SHA256`, copying its unverified mark. An apt fill
takes the paths in the order the resolver recorded them, so the release and index files (by-hash
keys) arrive before the pool files, and the filling server's pool lookups read the `Packages`
files the fill already wrote; an OCI fill takes a prefilled image's tag manifest (a meta entry,
so the holder's copy, stored with its digest copy and served with the holder's
`Docker-Content-Digest`), its manifests by digest and its blobs, each digest path verified
against its digest. A path may carry a query (a Hugging Face tree page key): it is split at the
first `?` and sent as the query. A path already stored as **meta** (a revision document, tree
page or tag manifest) is taken from the holder again, so the fill replicates the holder's copy;
without a holder, or when the holder fails, the local copy counts. Paths the holder does not
have count as the fill's failures, and the next run fills them again.

**States and codes.** A run moves `queued → resolving → filling → done | failed`. Codes:
`mirror.resolver_lost` (the resolver lost eligibility), `mirror.prefill_too_large` (more than
20 000 paths, or more than 512 KiB of encoded artifacts), `mirror.prefill_superseded`,
`mirror.prefill_stalled` (a queued or resolving run without progress for 6 h),
`mirror.prefill_failed`, `mirror.not_found`. A running report counts as progress when its results
or state changed **or its artifact path count grew** (kept in gateway memory per resolving run),
so a long Hugging Face entry, which reports files and not results for hours, does not stall. The
artifact bound limits what one run carries: a Hugging Face path is about 100 bytes encoded, so a
run holds roughly 5 000 Hugging Face files; the agent checks the bound before every progress
report and ends the run with `mirror.prefill_too_large` (without paths) once its artifacts would
exceed it, so a larger repository needs narrower patterns spread over several profiles. A fill
fails on its own with `mirror.prefill_stalled` after 6 h without progress, and with
`mirror.source_unknown` at once when its server loses the storage role or is known to lack
`mirror_serve`. A filling run ends `done` once every fill is done or failed, whatever made its
fills fail and in whatever order: fill failures, stalls included, do not fail the run, so the
outcome never depends on the order in which the reconcile meets its fills. The gateway reconciles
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
  and the work: `prefill` (whose route sources also carry each source's decoded `config`, in
  prefill runs only), `fills`, `cache_deletes` (id, source, prefix), `cache_entry_deletes` (id,
  source, key: exact one-entry deletes, only to a server declaring `mirror_cache_list`,
  [§3.5](#35-cache-deletes)) and `cache_lists` (id, source, prefix, after, limit). A flip of
  `mirror_cache_list` pushes the document, like one of `mirror_serve`.
- **`mirror`** to an AI server that declares `mirror_client`: `read_key`, `container_access`,
  `sources` (name, type, primary, endpoints `{server_id, host, port, tls, server_name}`). For an
  agent that also declares `mirror_oci_ports` a route source carries its `port_offset` (an `oci`
  source, below) and the **client config subset** the agent's setup status reads: `base_url` of
  an `apt` source (compared with the recorded `--apt` URL) and `library_prefix` of an `oci` source,
  sent only as `"true"` (the Docker Hub source, `--docker`); no other config value, and none to an
  older agent, whose document stays as before. A source whose stored config cannot be read carries
  none. The `transfer_config` push goes to agents that declare `storage_role`, `storage_target`
  or `mirror_client`, and a flip of `mirror_oci_ports` pushes the document.
- **Report `mirror`**: `prefill` (run state, entry results, artifacts per source and holder),
  `fills` (done, failed counts), `cache_deletes` (entries, bytes; the results of both delete
  arrays, by id), `cache_lists` (per request: its
  state `done` or `failed` with a code, the entries, `next` and `matched`, [§3.8](#38-cache-listings)).

**Port offsets and profile rules.** The gateway gives every profile source of a type whose
descriptor sets `own_port` (today `oci`) a **port offset** (`mirror_profile_sources.port_offset`,
migration 135; the profile DTO's `port_offset`): a source keeps its offset across writes of the
profile, wherever it moves in the order, and a new one takes the lowest offset (from 0) no other
source of the profile holds; every other source has none (`-1`). A request cannot set an offset.
A source of a type that no storage server reports right now keeps the offset it had, so ports stay
stable while a storage server is offline. On an AI server a source's port is the agent's
`oci_base_port` plus its offset ([§5](#5-the-forwarder)). A profile holds **at most 16 `apt` and
16 `oci` sources** (the `mirror-setup` limits of `--apt` and `--oci`) and at most one `oci` source
with `library_prefix` `true`; a profile write breaking a rule is `400 mirror.profile_conflict`. A
source write rechecks the profiles holding it against these rules and the coverage rules of
[§9](#9-prefill), naming the profile in the refusal, and refuses a type change between a type with
`own_port` and one without while a profile holds the source (its offsets, the clients' listeners
and their setup would no longer fit). The profiles' offsets are then assigned again and stored in
a **second write** after the source, the partial-write pattern of the other source writes: when it
fails, the source change stays stored, the documents of the affected servers are still published,
and the error is answered. A port offset is no prefill input: a change of offsets alone starts no
run.

**Budgets.** A document carries at most 64 prefill runs, 256 fills and 64 cache deletes (both
delete arrays together), and at
most 640 KiB of work; the first item always fits. Work already delivered (with progress) goes
first, then the rest, each oldest first. Cache list requests are outside the work budget: at most
two pending per storage server, each a few KiB at most. The agent caps a prefill run's artifacts at
512 KiB (beyond, the run fails `mirror.prefill_too_large` without paths) and the report's prefill
part at 640 KiB **less the encoded size of the cache list results** it carries (at most two of up
to 64 KiB each), deferring what does not fit as a bare `running`, so the mirror part stays within
640 KiB. The gateway drops an over-bound report mirror part on its own (64 runs, 256 fills,
64 deletes, 500 entries and 256 artifact groups per run) and still ingests the jobs. The cache
list results are bounded apart: one over its bounds (more than 200 entries, a key or cursor over
1024 bytes) fails its listing `mirror.bad_response` and the rest of the part stays; more than 2
results drop the list results only ([§3.8](#38-cache-listings)). A frame is 1 MiB: the
rest of a report is assumed to fit in about 380 KiB, which 1024 job rows do well.

**Cache listings on the gateway.** A list request is recorded in gateway memory only, for
2 minutes: a pending request leaves the document when it expires, and an answer stays readable for
2 minutes after it arrived. Per storage server at most 2 requests are pending and 4 answered
listings kept (its oldest leave first); over all servers at most 64 listings and 8 MiB of
agent-supplied entries are held (the oldest answered listings leave first). A result counts only
from the server whose document carried the request and only while it is pending; recording it
takes the request out of the document, which is republished, and the agent's repeats are
ignored. A result outside the wire contract (an unknown state, more entries than asked for, a
malformed cursor, `matched` below the entries listed) fails the listing `mirror.bad_response`; an
unusable entry is left out of the page instead ([§3.8](#38-cache-listings)); a failure keeps the agent's code when it is one of `[a-z0-9_.]`, at most 64
bytes. A request the agent leaves unanswered stays pending until it expires.

**Aging and emission.** Stalls and delivery stamps count for a server with the storage role that
is not known to lack `mirror_serve`; a document carries the section only when the feature is
declared. The agent's latest `mirror` and `mirror_client` blocks live in gateway memory and win
over the stored copies (`server_transfer_capabilities.mirror_json`, `mirror_client_json`), which
serve after a restart. The gateway checks a setup row's `flags` (at most 8, each 1 to 32 bytes of
`[a-z0-9-]`) and drops a row that breaks them. In the `mirror_client` block it reads
`oci_base_port` and a source row's `port` as `0` outside `0`..`65535`, and keeps a source row's
`code` only as a token of `[a-z0-9_.]` within the token bound (the agent sends
`mirror.port_unavailable`), dropping it otherwise.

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
| List a storage server's cache (the cache browser) | Its viewers and managers |
| Delete a storage server's cache (by prefix, or one entry exactly) | Its managers (`403 storage.manage_forbidden` for a viewer) |
| Read an AI server's mirror | Who may view the server |

The read routes show other servers only as far as the caller may view them, the portal's
no-leak rule: for a caller without system scope, a source's `served_by` and a profile's
`assigned_servers` leave out the servers they cannot view, and a prefill run shows such a
resolver, fill server or fill holder with a blank id and name (the fill's progress stays; the
portal labels it "server not visible"). An AI server's mirror blanks a source's
`active_server_id` (the storage server its forwarder last used) when the caller cannot view that
server; the portal then shows `-`. A manager of one storage server thus learns nothing about
the rest of the fleet.

**Cache listings over the API.** `POST .../storage-servers/{id}/mirror/cache-listings` with
`{source, prefix, after, limit}` answers `202` with a pending listing; `GET
.../cache-listings/{listing}` answers it (`pending`, then `ready` with the entries, `next` and
`matched`, or `failed` with `error_code`). A request is refused with `400 mirror.config_invalid`
(an invalid source name, a prefix or cursor over 1024 bytes or not printable text, a limit outside
0 to 200, an agent known to lack `mirror_serve` or a server that serves no source),
`409 mirror.cache_list_unsupported` (an agent not known to declare `mirror_cache_list`) or
`429 mirror.cache_list_limit` (two requests of the server pending, or no room among the cached
listings); an unknown or expired listing, or one of another server, is
`404 mirror.cache_list_expired`.

The portal's **Mirror** area is shown in system admin mode only. A profile marks one primary
source per type whose descriptor sets `primary` (the editor offers the flag only there), and its
prefill editor shows structured fields for a `huggingface` entry (repository, type, revision,
include and exclude patterns) and a `files` entry (URL, optional SHA-256), sent as canonical JSON;
the source editor shows a note for a type whose descriptor sets `unverified`. A storage server's
page has a mirror section (settings, usage, the cache browser, prefill for the profiles that
include a source it serves); an AI server's page shows its profile, container access, per-source
state (with each OCI source's port, or the label of `mirror.port_unavailable`), the config and
setup states, the `mirror-setup` commands and the OCI routes.

The phase 3 additions: the profile editor shows the port offset of each source of an `own_port`
type ("port +N, relative to the OCI base port"), and its prefill editor has an `apt` entry (a
package field checked against the gateway's rule) and an `oci` entry (an image reference field,
with the profile's target platform shown, the default taken from the descriptor's `oci_platform`
field). A setup command marked `apt_toggles` gets two checkboxes, "Mirror only (exclusive apt
sources)" (`--exclusive`, with its explanation) and "Ignore Valid-Until"
(`--apt-ignore-valid-until`, with a warning that signed package lists are then accepted after
their validity while the mirror is offline); they only append the flag to the printed command
and are not stored. A command marked `docker_restart` gets the hint to restart Docker when
`mirror-setup` reports that `daemon.json` changed, and that this stops running containers. The
**OCI routes** (`oci_routes`: source, port, registry, Docker Hub flag, in profile order) say, per
OCI source, how to pull through the mirror: for the Docker Hub source the port to pull through or
to set as the daemon's mirror, for any other source the rewritten reference
(`<registry>/<image>` pulled as `127.0.0.1:<port>/<image>`), and "no port available" for a route
with port `0` (an agent that does not declare `mirror_oci_ports`, or an unusable port).

**The cache browser** lists one of the sources the server serves, filtered by a key prefix, page
by page (Next, Back), with each entry's key, size, origin, kind and an "unverified" mark, and the
count of matching entries. It requests a listing and polls it every second, at most 30 times,
while it is pending; an expired or failed listing ends the polling with its error. A manager also
gets a delete button per row (an exact delete of that key) and a delete of everything below the
filter prefix, each after a confirmation. Since no route reads a delete's progress, the browser
shows the queued delete and lists the page once more 3 s later; a manual "Show" refreshes it again
(an agent runs a delete in the background but answers a listing at once, so a listing right after
a delete can still show the entry). There is no list of earlier deletes.

## 13. NetBird and the trust model

**NetBird.** While policy management is on, the gateway reconciles one policy per storage server
that serves a source, `op-gw-mirror-<storage server id>`
([Networking §14](networking-mesh.md#14-storage-mirror-policies-op-gw-mirror)): accept, TCP,
unidirectional rules on its listen port, from each AI server whose profile holds a source it
serves (and is not known to lack `mirror_client`), and from every other storage server that
serves a source. There is no linger.

**Trust model.** The mirror guarantees completeness and integrity, not trust:

- Every file is checked against the hash its upstream publishes, a file without one is refused,
  signed metadata reaches clients unchanged, and rewritten unsigned pages keep every hash
  (a Hugging Face tree page loses only `xetHash`). What an upstream publishes is trusted as
  published.
- **The stated exception is `files`.** Its upstream publishes no hash: what a `files` source
  fetches on demand is stored and served marked unverified (`X-OP-Mirror-Unverified: 1`), and is
  verified only when a prefill entry names its SHA-256. Only a type whose descriptor sets
  `unverified` reaches that path.
- Reads need a key: a per-AI-server read key or a storage server's peer key, each scoped
  ([§4](#4-keys-and-scopes)). The storage server is not an open proxy
  ([§3.3](#33-the-upstream-fetcher-no-open-proxy)); a wildcard redirect host widens the allowlist
  to the subdomains an administrator names.
- On an AI server **any local process can use the forwarder** on loopback, and with container
  access, any container on the Docker bridges; the forwarder adds the key for them. The read
  key's scope bounds what they can reach.
- A fill trusts the holder's metadata (its project page, its tree page, its stated SHA-256 and
  unverified mark); the holder is a storage server the administrator configured, reached with a
  peer key.
- The Hugging Face `X-Error-Message` reaches the client's answer as the hub sent it (bounded to
  256 printable ASCII bytes); it is never logged or reported.
- **apt signatures** are checked by the clients only, against their own keyrings: the mirror
  passes the release files unchanged and binds every other file to them by hash
  ([§3.9](#39-the-apt-adapter)). The resolver's private `apt-get` tree marks every source
  `trusted=yes`, since `apt-get` there only fetches; nothing it fetches is installed, and every
  file is still checked against the release by the adapter. An AI server's twins keep the
  original's `Signed-By`.
- **`--apt-ignore-valid-until`** is the operator's trade-off: with it, an AI server's apt accepts
  a signed release after its `Valid-Until` (`security.debian.org` sets 7 days), so a long offline
  period keeps working, at the cost of apt's protection against a stale or frozen release; the
  portal warns before it adds the flag.
- **The OCI credential** goes to the token realm only, which must be the source's base host or
  its `auth_host` ([§3.10](#310-the-oci-adapter)); an administrator who sets `auth_host` sends the
  credential to that host.
- The OCI listeners ([§5](#5-the-forwarder)) are open to local processes and, with container
  access, to containers on the Docker bridges, like the main port; `--containers` makes the
  Docker daemon treat the `docker0` addresses of the OCI ports as insecure (plain HTTP) registries.
- Prefill lists are administrator input; `uv` and `apt-get` run with the storage agent's rights.

## 14. Limits

- **Five types.** The `conda`, `npm` and `maven` types are later phases; so are their tool
  settings and client files.
- **apt:** `deb-src` entries and source packages are not served (only binary `Packages` groups
  are indexed, and a twin is `Types: deb`). Only `Packages`, `Translation` and the optional index
  targets cnf `Commands-<arch>` and dep11 `Components-<arch>`, `icons-48x48` and `icons-64x64` are
  prefilled; other optional targets (`Contents-*`) are fetched on demand only, so an offline
  client that enables them fails its update on them. A by-hash request is served only for a hash
  the suite's held release lists: during a release roll-over a client still on the superseded
  release gets a plain `404` for its by-hash requests until it fetches the new release. A pool
  file listed only in a superseded `Packages` file the store still holds, or a newer `.deb` that
  an older held `Packages` does not list, is a plain `404` with no failover to another storage
  server (failing over would need staleness heuristics). Apt prefill needs a Debian-family storage
  server with `mirror_tool_apt_get`. `ports.ubuntu.com` (Ubuntu's archive for arm64 and other
  architectures) is no preset; an administrator adds it as a source.
- **OCI:** `tags/list`, `_catalog`, referrers and pushes are not served. A registry that
  challenges with `Basic` is not supported. Only Docker Hub is configured through Docker's
  `registry-mirrors` (Docker consults it for Docker Hub alone); every other registry is pulled by
  its rewritten reference `127.0.0.1:<port>/<image>`. containerd's `hosts.toml` and podman's
  `registries.conf` are not written. Docker Hub's anonymous pull limits apply to the storage
  server's address; a `credential_env` raises them.
- **Setup:** a profile holds at most 16 `apt` and 16 `oci` sources. `mirror-setup` never restarts
  Docker, and a `daemon.json` that is not a plain JSON object file is not changed.
- No sync between storage servers: the `sync` column of `mirror_sources` exists unused (the
  portal shows it read-only as "phase 5, inactive"), and peers share artifacts only through
  prefill fills.
- No per-AI-server usage view: the read key identifies the AI server to the storage agent, but
  store entries do not record which key fetched them, and the portal shows usage per source and
  storage server only.
- **Hugging Face:** `POST .../paths-info` (`HfFileSystem.info` on an unlisted path, the `datasets`
  library's file system) is not served: the listener, the forwarder and the internal endpoint
  carry `GET` and `HEAD` only. Spaces are not served. A revision with `/` (`refs/pr/1`) works on
  demand, but its revision document is not reported by a prefill run and so not replicated by
  fills. A client that reaches a storage listener without `X-OP-Mirror-Base` (not through the
  forwarder) gets a query-only relative `Link`, which `huggingface_hub` does not follow. A run
  carries roughly 5 000 Hugging Face files ([§9](#9-prefill)).
- **Files:** a URL with a query, or whose path contains `?`, is refused, so a download that
  authenticates or selects through its query (a signed URL) is not supported; nor is a moving
  pointer a source's `mutable_paths` names. A file fetched on demand stays unverified until a
  prefill entry names its hash.
- A WSL distro whose install helper lacks `mirror_env_hf` gets the pypi environment only, also for
  runtime starts in it, and its setup row offers no `--hf`/`--no-pypi`.
- The cache browser lists only the sources the server serves now; the API also lists a leftover
  source. A delete's progress is not readable on its own ([§12](#12-rights-and-the-portal)).
- A source rename is a new source to the caches: the storage servers keep the old name's
  entries (under `keep` they still count against the cap) until a cache delete of the old name.
- Native Windows and macOS programs are not configured: the Windows agent writes no native file
  (its WSL distros are configured), and `mirror-setup` runs on Linux only.
- Query strings on pypi index file links are dropped when a page is rewritten, so an index that
  authenticates its file downloads through link queries (signed URLs) is not supported.
- The PyTorch index roots are HTML with root-relative links that break under the mirror; `pip`
  and `uv` never read an index root, only project pages.

**Known residuals.** An address or certificate change reaches AI servers only at their next
poll ([§10](#10-endpoints-and-the-network-path)). A fill's integrity rests on the holder's
metadata, and one holder serves a fill ([§9](#9-prefill)). The report budget assumes the
non-mirror part of a report stays under about 380 KiB ([§11](#11-documents-reports-and-budgets)).
The key grants are outside the storage document's work budget, so a storage server with a few
thousand mirror clients would outgrow the 1 MiB frame. A cache delete does not stop a fetch
already in flight: an artifact committed after the delete stays until the next delete.

## 15. Error codes

Storage listener and forwarder: `mirror.unauthorized`, `mirror.source_unknown`,
`mirror.source_forbidden`, `mirror.host_not_allowed`, `mirror.integrity_unknown`,
`mirror.integrity_failed`, `mirror.space_exhausted`, `mirror.upstream_failed`, `mirror.io_failed`,
`mirror.method_not_allowed`, `mirror.bad_request` (a malformed Hugging Face or files path or
query; the forwarder's `421` for a foreign `Host`), `mirror.mutable_path` (a files moving
pointer), `mirror.port_unavailable` (a source row of the `mirror_client` block: the source's OCI
port cannot be used or bound, [§5](#5-the-forwarder)). The `oci` adapter answers in the OCI error
format (`UNAUTHORIZED`, `DENIED`, `MANIFEST_UNKNOWN`, `BLOB_UNKNOWN`, `NAME_INVALID`,
`TAG_INVALID`, `DIGEST_INVALID`, `UNSUPPORTED`, `UNKNOWN`), the mirror's code, `mirror.miss_offline`
for a miss offline, in `detail.mirror_code` ([§3.10](#310-the-oci-adapter)). The Hugging Face adapter also passes the hub's own `401`, `403` and `404` with its
`X-Error-Code` and answers `404 EntryNotFound` only for a listing that ended without the file
([§3.6](#36-the-huggingface-adapter)). Prefill,
fills and deletes: see [§9](#9-prefill) (among them `mirror.prefill_host_unsupported` and
`mirror.prefill_no_platform`) and [§3.5](#35-cache-deletes); cache listings:
`mirror.config_invalid` and `mirror.bad_response` ([§11](#11-documents-reports-and-budgets)).
Portal API: see [API surface](../reference/api-surface.md#storage-mirror).

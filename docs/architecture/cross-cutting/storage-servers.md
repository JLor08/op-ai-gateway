# Storage Servers: Roles, Rights, Catalog, Transfers and Disk Telemetry

A server can carry the role `storage` beside (or instead of) `ai`, the management
right for it is separate from the right to manage AI servers, a resource group can
grant storage access independently of routing, and the ServerAgent reports the
volumes behind its storage and install directories. On top of that the gateway
keeps a **catalog** of the packages (binaries and models) on each storage server and
the agent of a storage server stores them: files arrive through a **chunked browser
upload** or a **Hugging Face import**, both driven by a per-agent **transfer
document** that the agent reports against. A package can then be **copied from a
storage server onto AI servers** ([§16](#16-copy-jobs)): the target pulls it under a
per-job secret, verifies it against the gateway's catalog and installs it into its
install directory. This document describes what exists today. The install ledger and
the installed-binary allowlist do not exist yet; see [§18](#18-planned-and-not-built)
for the boundary.

Decision records: [ADR-131](../09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule)
(roles and the infrastructure rule),
[ADR-132](../09-architecture-decisions.md#adr-132--storage-access-provisions-are-a-separate-set-and-never-grant-routing)
(storage-access provisions),
[ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)
(jobs are desired state, results are reported upward),
[ADR-134](../09-architecture-decisions.md#adr-134--upload-bytes-stream-chunk-by-chunk-through-the-gateway-to-a-per-session-secret-storage-listener-and-are-never-stored-there)
(upload bytes stream through the gateway and are never stored there),
[ADR-135](../09-architecture-decisions.md#adr-135--the-copy-target-pulls-under-a-per-job-secret-bound-to-package-requester-and-expiry-verifies-against-the-gateway-catalog-stages-inside-the-install-dir-and-renames-atomically)
(the copy target pulls, verifies against the catalog and renames atomically) and
[ADR-136](../09-architecture-decisions.md#adr-136--storage-copy-reachability-is-a-gateway-managed-netbird-family-with-a-24-h-linger)
(storage copy reachability is a gateway-managed NetBird family with a 24 h linger).

## 1. Server roles

`ai_servers.roles` ([migration 126](../reference/data-model.md#4-migration-history-128-migrations))
is a comma-joined list in canonical order, `text not null default 'ai'`. The
vocabulary is exactly `ai` and `storage`; a server carries at least one. Every
row that existed before the migration reads back as `ai` only, so an AI-only
installation behaves exactly as before.

| Writer | Effect |
|---|---|
| `CreateAIServer` (`POST /api/portal/servers`, optional `roles`) | Sets the roles at creation; absent means `ai`. |
| `UpdateServerRoles` (`PUT /api/portal/servers/{id}/roles`) | The only later writer. The full-row `UpdateAIServer` never writes `roles`, so an unrelated edit cannot change them. |

`PUT .../roles` takes `{"roles":[...]}` and answers the server DTO.
Removing `ai` from a server that still has applications is refused with
`409 server.role_in_use`; an empty list is `400 server.roles_empty`, a name
outside the vocabulary `400 server.role_unknown`. A server whose roles are
`storage` only is not an AI server: the AI listing, routing and application
surfaces do not offer it, and `GET /api/portal/storage-servers` lists the
storage-role servers the caller manages on the storage side.

## 2. Rights

Two co-manager flags exist side by side on `user_group_managers`
(`can_manage_servers` for the `ai` role, `can_manage_storage_servers` for the
`storage` role). Neither grants the other. The new flag defaults **off**, unlike
the older ones, also for the memory directory and the portal's default
permission set: a new write right is granted explicitly. Owners of the group
hold it implicitly, like the other flags
([Security §12](security-auth-rbac.md#12-delegated--resource-scoped-authorization)).

The gates live in `internal/portal/service_server_access.go`. System scope and
`server_owners` always pass every gate.

| Gate | Passes when | Otherwise |
|---|---|---|
| `authorizeServer` | the server carries `ai` and the caller holds the AI side | 404 `ErrServerNotFound` |
| `authorizeStorageServer` | the server carries `storage` and the caller holds the storage side | 404 |
| `authorizeServerView` | the caller holds the side of **any** role the server carries | 404 |
| `authorizeServerInfra` | the caller holds the right of **every** role the server carries | 404 when none is held (no existence leak); 403 `server.role_right_missing` when some are held |

Server infrastructure uses `authorizeServerInfra`: update, admin-group links,
delete, energy configuration, agent-token generate/revoke, the NetBird key, the
certificate and HTTPS-switch overrides, resource-group membership, and role
changes. A caller who can see a dual-role server through one right but lacks the
other gets the 403, because a dual-role server's infrastructure is shared by
both roles. For an `ai`-only server every gate reduces to what it was before.

The server-admin-group candidates route
(`GET /api/portal/server-admin-group-candidates`) takes an optional `roles`
query (`ai,storage`): the offered groups are those where the caller holds the
right of every named role. A name outside the vocabulary is
`400 server.role_unknown`.

**Catalog view versus manage.** The package catalog of a storage server has two
audiences, decided in `internal/portal/service_storage_catalog.go`:

| Gate | Passes when | Otherwise |
|---|---|---|
| `authorizeStorageCatalog` (read) | the caller passes `authorizeStorageServer`, **or** reaches the server through a storage-access provision (`StorageVisibleServerIDs`: the servers they manage plus the storage servers of resource groups whose storage provisions name them) | 404 |
| `authorizeStorageManage` (write) | the read gate passes **and** the caller holds the storage right | 403 `storage.manage_forbidden` for a viewer, 404 for a stranger |

A viewer reads `GET .../packages` (the same catalog; `can_manage` is `false` and
`hf_token_configured` is hidden). Everything else is behind the manage gate: the
job list, deleting a package, creating and relaying an upload, the Hugging Face
listing and import routes, and cancelling a job. `GET /api/portal/storage-servers`
still lists the servers the caller **manages**; a viewer reaches a catalog by its
server id.

## 3. Storage-access provisions

`resource_group_storage_provisions` (migration 126) holds the same
`(resource_group_id, target_kind, target_id)` shape as the routing provisions,
in its own table, with cascade on the resource group.

- `GET /api/portal/resource-groups/{id}/storage-provisions` lists the targets
  (same gate and body as `/provisions`).
- `PUT /api/portal/resource-groups/{id}/storage-provisions` replaces the set.
  The caller must manage the resource group **and** pass
  `authorizeStorageServer` on at least one storage-role server in it; otherwise
  `403 resource_group.storage_provision_forbidden`. System scope bypasses the
  second check. Targets are validated against the caller's visible landscape
  before anything is written.

The two sets never imply each other: a routing provision grants routing and no
storage access, a storage provision grants storage access and no routing. A
storage server that is in no resource group is visible only to its managers,
whatever `resource_provisioning_enforce` says. The set is recorded and editable,
and the one thing that consumes it is the read gate of the catalog
([§2](#2-rights)); nothing consumes it to authorize a transfer.

## 4. Agent directories

The ServerAgent (0.28.0, features `disk_telemetry` and `storage_role`,
[Agent runtime §7](agent-runtime-manager.md#7-feature-negotiation)) takes four
optional absolute directories:

| Config key | Env | Kind on the wire |
|---|---|---|
| `storage_binaries_dir` | `OP_AGENT_STORAGE_BINARIES_DIR` | `storage_binaries` |
| `storage_models_dir` | `OP_AGENT_STORAGE_MODELS_DIR` | `storage_models` |
| `install_binaries_dir` | `OP_AGENT_INSTALL_BINARIES_DIR` | `install_binaries` |
| `install_models_dir` | `OP_AGENT_INSTALL_MODELS_DIR` | `install_models` |

They resolve from the file and the environment only; there is no flag form, and
a relative path is a startup error. All four drive disk telemetry. The two
`storage_*` directories also switch on the **storage role** of the agent
(`storage.New` in `server-agent/internal/storage`): with either one set the agent
opens it, keeps the packages in it and starts the listener
([§9](#9-the-storage-listener)). The two `install_*` directories switch on the
**copy-target role** (`install.New` in `server-agent/internal/install`): with either
one set the agent opens it (`<dir>/.staging` is created inside) and installs the
packages that copy jobs pull onto it ([§16](#16-copy-jobs)); the agent declares
`storage_target` and reports an `install` block in its telemetry sample,
`{binaries_dir, models_dir, max_concurrent_transfers}`, which the gateway validates
(concurrency 1 to 16) and keeps in `server_transfer_capabilities.install_json`. If
either role fails to start the agent logs it and carries on with its other roles.

**Storage and install directories must not overlap (R39).** Both roles keep per-job
staging under `<dir>/.staging`, and each role's first-document sweep removes every
staging entry that is not one of its own jobs. `config.Validate` therefore refuses a
storage directory that is equal to, or nested in (or around), an install directory,
compared after cleaning and case-insensitively on Windows and macOS; so do two
directories of one role that are strictly nested (equal ones are fine). An operator who
wants both roles on one disk uses two sibling directories. A violation is a startup
error. When both roles run, they share one space tracker (`diskspace.Reservations`), so
neither overcommits a volume the other writes to.

Six more keys configure the role. They too resolve from the file and the
environment only (no flag form):

| Config key | Env | Meaning | Default |
|---|---|---|---|
| `storage_listen` | `OP_AGENT_STORAGE_LISTEN` | Bind host of the storage listener | empty, see below |
| `storage_listen_port` | `OP_AGENT_STORAGE_LISTEN_PORT` | Its TCP port, 1 to 65535 | `8700` |
| `storage_hf_token_env` | `OP_AGENT_STORAGE_HF_TOKEN_ENV` | The **name** of the environment variable that holds the Hugging Face token (`[A-Za-z_][A-Za-z0-9_]*`); the token itself is never configured | unset |
| `storage_hf_endpoint` | `OP_AGENT_STORAGE_HF_ENDPOINT` | Hugging Face base URL: absolute `http(s)`, no credentials, query or fragment | `https://huggingface.co` |
| `storage_max_concurrent_transfers` | `OP_AGENT_STORAGE_MAX_CONCURRENT_TRANSFERS` | Hugging Face imports and served copies counted at the source, and copies pulled at a target, at once; 1 to 16 | `2` |
| `storage_max_transfer_mbps` | `OP_AGENT_STORAGE_MAX_TRANSFER_MBPS` | Aggregate rate cap in Mbit/s, `0` = unlimited | `0` |

An explicit `0` for the port or the concurrency is a startup error.
`storage_max_concurrent_transfers` is also the copy-target role's own cap of copies
it pulls at once (the installer runs no more, and reports the surplus as `queued`),
reported in the `install` block. `storage_max_transfer_mbps` is a cap on the transfers
the storage server **serves**, the copies of [§16](#16-copy-jobs): one token bucket
shared by every served copy response (burst 1 MiB, writes paced in 64 KiB steps) holds
their sum to `mbps * 125 000` bytes per second. It limits neither uploads nor Hugging
Face imports (R26).

The **bind host is resolved once, when the agent starts.** An explicit
`storage_listen` wins; when it is empty and a `cert_dir` is configured the agent
derives the host the way the runtime router does (the gateway-issued leaf's own
identity, [Agent runtime §4.6](agent-runtime-manager.md#46-the-bind-host-is-operator-controlled)); with neither it binds
all interfaces and logs a startup warning. A changed network interface or leaf
therefore needs an agent restart. A failed bind is not fatal: the agent reports
`listening: false` and the rescan loop retries the bind every 5 minutes.

The agent reports its role state in the telemetry sample's `storage` block:
`{binaries_dir, models_dir, listen_port, listening, tls, hf_token_configured,
max_concurrent_transfers, max_transfer_mbps}`, booleans for the directories (never
the paths) and for whether the token variable is set. The gateway ignores a block
whose port is outside 1 to 65535, whose concurrency is outside 1 to 16 or whose
cap is negative, stores a valid one in `server_transfer_capabilities.storage_json`
and derives the **storage status** the portal shows from it. A role is
**effective** when the agent declared `storage_role`, reported capabilities and has
at least one storage directory. The token lives only on the storage server: the
portal shows "token configured" yes or no, never a value, and hides even that from
a viewer.

## 5. Disk telemetry

Each telemetry sample may carry `disks[]`, one entry per volume:
`{volume, dirs, total_bytes, free_bytes, read_bytes?, write_bytes?}`. `dirs`
lists the kinds (never the paths) that live on the volume, `volume` is the
mount point or drive.

Agent side:

- Directories on one volume are merged into one entry.
- A directory whose volume cannot be resolved is reported as
  `volume = "unresolved:<kind>"`, one entry per kind, without I/O counters (read/write). The
  portal shows it as unknown rather than guessing.
- A failing or hung directory is skipped: each call is bounded by the collect
  timeout, so one stalled mount cannot delay the sample.

Gateway ingest (`internal/gateway/agent_ingest.go`) sanitizes the list before it
is stored in `server_telemetry_samples.disks_json`
([migration 127](../reference/data-model.md#4-migration-history-128-migrations),
default `'[]'`, so older rows read as no disks): entries with `free > total`,
`total == 0`, an empty volume or no known kind are dropped; unknown kinds are
stripped from `dirs`; a duplicate volume keeps its first entry; at most 16
entries are kept. The performance history and live view expose them as `disks`
([Telemetry §8.2.9](telemetry-usage-observability.md#829-disk-telemetry)).

## 6. Portal

- A **Speicher** panel in the performance section of a server shows capacity,
  free space and I/O per volume.
- The **Storage-Server** section at `/storage-servers` lists the servers from
  `GET /api/portal/storage-servers`; the AI server list no longer shows
  storage-only servers. A storage server opens into two sections:
  - `StorageCatalogSection` shows the status of the role, the packages (state,
    kind, size, source) and the actions of a manager: upload, Hugging Face import
    and delete. It reloads every 2 s while any package is ingesting or deleting.
  - `StorageJobsSection` shows the active jobs with live progress (phase, bytes,
    rate, ETA, current file) and a cancel action, polled every second while a job
    is active (backing off to 5 s on failures), and the history below it, which
    can be extended.
- `StorageUploadDialog` and the engine in `api/storageUpload.ts` send a package
  chunk by chunk ([§10](#10-chunked-uploads)); `HFImportDialog` requests a
  listing, polls it once a second for at most a minute and imports the chosen
  files ([§11](#11-hugging-face-import)).
- The co-manager editor offers **Storage-Server verwalten**
  (`can_manage_storage_servers`).
- The resource-group provision editor has a **Storage-Zugriff** entry that reads
  and writes the storage provisions.

## 7. The storage catalog

The gateway holds the catalog; the agent keeps a manifest of what is on its disk.
Four tables carry it ([Data Model](../reference/data-model.md#storage-servers),
[migration 128](../reference/data-model.md#4-migration-history-128-migrations)):
`storage_packages`, `storage_package_files`, `storage_jobs` and
`server_transfer_capabilities`.

**A package** is a binary or a model on one storage server.

| | Binary | Model |
|---|---|---|
| Key (unique per server) | `(name, version)` | `(category, name)` |
| `category` | none | `chat`, `embedding`, `reranker`, `image`, `asr`, `tts` or `other` |
| `version` | required, a safe segment | **none**: a model has no version (R25); a version is `400 storage.version_not_allowed` |
| Files | exactly one archive, named `<version>.zip` or `<version>.tar.gz` by the server | 1 to 64 files for an upload, up to 2000 for an import, each a relative path of 1 to 8 safe segments |
| On disk (agent) | `<binaries_dir>/<name>/<version>.<zip\|tar.gz>` | `<models_dir>/<category>/<name>/<rel_path>` |

The agent also keeps `.catalog/<package id>.json` (the manifest: files with size,
SHA-256 and mtime) and `.staging/<job id>/` (work in progress) inside each storage
directory. Every filesystem operation below a storage directory goes through an
`os.Root` opened once, and every path is computed from validated segments, never
taken from a document. The agent never creates symlinks; a symlink planted inside
the directory by someone who can write there is accepted residual risk (it can
redirect a delete or a stat inside the same root, never outside it). A model owns
its whole `<category>/<name>` directory: an install refuses a directory that holds
anything but the package's own files.

**States.** `ingesting` (a job is bringing the files), `ready`, `failed` (the
`error` column holds a code), `deleting` (a delete job is running) and `missing`
(the files left the disk, [§13](#13-drift)). A package that is not `failed` blocks
its key (`409 storage.package_exists`); a `failed` one is replaced by the next
upload or import of the same key, unless its files may still be on the agent's disk
(`upload.result_mismatch`, `hf.result_mismatch`, `job.cancelled_installed`), in
which case only a delete through the agent frees the name. A key whose package is
`deleting` is `409 storage.package_busy`.

**IDs.** A package id is `spk_`, a job id `sjb_`, a Hugging Face list request
`hfl_`, each followed by 16 random bytes in lowercase hex (32 characters). The
agent accepts only ids matching `^[a-z0-9][a-z0-9_-]{0,63}$` for manifests, staging
directories and job ids. An upload's session secret is 32 random bytes, sealed in
`storage_jobs.secret_sealed` like other secrets
([ADR-007](../09-architecture-decisions.md#adr-007--secrets-at-rest-the-encplain-scheme)).
On a disk-backed store without the gateway's encryption key an upload is refused with
`409 storage.secret_key_required` (the in-memory store keeps it as `plain:`).

**Routes** (all on the portal API, `gateway:use`, behind the gates of
[§2](#2-rights); [HTTP API Surface](../reference/api-surface.md)):

- `GET /api/portal/storage-servers/{id}/packages` returns
  `{packages, can_manage, status}`, packages sorted, each with `id`, `kind`,
  `category`, `name`, `version`, `archive_format`, `source` (`upload` or
  `huggingface`), `hf_repo`, `hf_revision`, `state`, `error`, `size_bytes`,
  `unpacked_bytes`, `files[]` (`rel_path`, `size_bytes`, `sha256`), `entry_count`
  (a binary's archive entries) and `created_at`.
- `DELETE /api/portal/storage-servers/{id}/packages/{pkg}` answers the delete job.
  A `ready`, `missing` or orphaned (`ingesting` or `deleting` with no queued or
  running job behind it, [§12](#12-ingest-jobs-progress-and-history)) package becomes `deleting` behind a
  `storage_delete` job whose snapshot records the state to return to; the agent
  removes exactly the files of its manifest and then the empty directories above
  them, and the outcome removes the row. A `failed` package with nothing on disk
  is removed at once (a finished job is kept as the audit trail). A package with
  any queued or running job other than a copy is `409 storage.package_busy`; a delete
  cancels the package's queued and running copies first (`copy.package_deleted`).

## 8. The transfer document and reports

Storage work is **desired state**, never a command ([ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)).
The gateway derives one **transfer document** per agent from its running jobs and
the agent reports upward against it. The delivery is the runtime-config one
([Agent runtime §8.1](agent-runtime-manager.md#81-gateway-mode-push-poll-and-a-disk-cache)):
a complete document with its `etag` as a WebSocket `transfer_config` frame, the
authoritative `GET /api/agent/v1/transfers` (ETag-conditional, `Cache-Control:
no-store`, `304` on a match, a static `500 transfers.read_failed` when the
derivation fails so the agent keeps what it applied) at start, on every reconnect
and as a 60 s poll backstop, and an on-disk last-known-good cache
(`server-agent-transfers.cache.json`, beside the runtime cache) read before any
gateway contact. A WebSocket push is one worker per server, like the runtime
config's, and is sent only to an agent that declared `storage_role` or `storage_target`.

**Feature negotiation.** The gateway declares `storage_transfers` (gateway-only);
the agent fetches and applies nothing while the gateway does not. The agent
declares `storage_role` (it can be a storage server) and `storage_target` (it can be a
copy target), both agent-only, and the gateway delivers and accepts nothing for an
agent that declared neither; the document's `target` section is derived only for an
agent that declared `storage_target`. The agent applies the **first** document it holds as
authoritative for its staging, so the driver never applies before a real document
(cache, a `200` or a valid push) is held, and the gateway never serves a document
it did not derive: an empty one would make the agent delete the staging of every
job.

**Held documents (R40, R41).** The gateway answers `GET /api/agent/v1/transfers` with
`503` and `Retry-After: 1` instead of a document in two cases, and never pushes a
held document:

- `transfers.agent_features_pending`: the agent's feature declaration is not known yet
  (after a gateway start, until its first telemetry sample). Whether the document has a
  `target` section depends on `storage_target`, and an agent handed a document without
  one drops every copy and deletes its staging. When the declaration becomes known, or
  `storage_role` or `storage_target` flips, the ingest pushes the document (the same
  place the runtime config is pushed).
- `transfers.copy_derivation_pending`: a running copy of the agent's cannot be derived
  and there is no earlier derivation to fall back on ([§16](#16-copy-jobs), derivation
  grace), so the document is held for the same grace instead of omitting the copy.

The agent keeps the document it applied (or its cache) on every status but `200`, so a
`503` changes nothing on the agent.

**The document** is `{etag, storage?, target?}`. `storage` is present only while the
server carries the `storage` role and holds five arrays:

| Array | Entry |
|---|---|
| `uploads` | `{job_id, secret_sha256, package, expected_sha256?}`: one browser upload the agent accepts; `expected_sha256` is an optional map from a file's `rel_path` to its expected SHA-256. Only the SHA-256 of the session secret travels, never the secret. |
| `hf_lists` | `{request_id, repo, revision}`: a repository to list |
| `hf_imports` | `{job_id, package, repo, commit, files[]}`: one import; each file `{path, rel_path, size, lfs_sha256?, blob_id?}` |
| `deletes` | `{job_id, package_id}`: a package to remove |
| `grants` | `{job_id, package_id, files[], requester_addrs[], secret_sha256, expires_at}`: a running copy the storage listener serves ([§16](#16-copy-jobs)); `files` is the gateway manifest (`rel_path`, `size`, `sha256`) and only the secret's hash travels |

`target` is present only for an agent that declared `storage_target` and holds
`copies[]`, one `{job_id, package, entries?, unpacked_bytes?, source, secret,
expires_at}` per running copy onto this server: `package` is `{id, kind, category,
name, version, archive_format, files[]}` with the gateway manifest, `entries` and
`unpacked_bytes` (binary only) come from the job's snapshot, `source` is `{host, port,
tls, server_name?}` and `secret` is the plaintext copy secret (the target needs it to
authenticate; see the cache seal below).

Entries come from the **running** jobs whose source is this server (a queued
import is not delivered until it starts) plus the pending list requests; a running copy
adds a `grants` entry to its source and a `copies` entry to its target. A job
whose package snapshot cannot be read is failed (`job.snapshot_invalid`) instead of
blocking the others.

**On-disk cache and the copy secret.** The last known-good document is cached beside the
runtime cache (`server-agent-transfers.cache.json`). A `target.copies[].secret` is a
bearer credential, so with an `agent_key` configured it is **AES-256-GCM sealed** in the
cache file (`sealed:v1:` prefix, key = the `op-ai-gateway/transfer-cache/v1` subkey of
the agent key, AAD = the job id, so a secret moved to another job does not open); the
in-memory document keeps the plaintext. The seal is the shared leaf package
`internal/cacheseal`, which the runtime-config cache uses for its `api_token` too
([Agent runtime §8.1](agent-runtime-manager.md#81-gateway-mode-push-poll-and-a-disk-cache));
each cache walks its own document. Without an `agent_key` the secret is stored plaintext
in the cache file, which is written `0600`. An old plaintext cache is read as is and
resealed on the next write. A sealed secret that cannot be opened (another key, no key, a
corrupt payload, a secret moved to another job) is **dropped to empty** with a Warn that
never carries the value: the copy stays in the document but is **not runnable**, so it
neither dials nor fails and stays `queued` until the next gateway document replaces it
with one that carries the secret, and the cached document's ETag is cleared, so the first
fetch goes out without `If-None-Match` (a conditional one would get `304` for the unchanged
document and never deliver the secret again) and counts as changed. The `grants` of a
storage agent carry only a hash and are cached as they are.

**The report** goes upward as the WebSocket frame `transfer_report` or, for a POST
transport, `POST /api/agent/v1/transfer-report`, the same payload: `{jobs[],
hf_lists?[]}`. The agent posts it every second while it has anything to say. Each
`jobs[]` entry is `{job_id, phase, bytes_done, bytes_total, rate_bps,
current_file?, error_code?, error_message?, result?}`; the phases are `queued`,
`transferring`, `verifying`, `extracting`, `installing` and the terminal `done`,
`failed`, `cancelled`. A `result` is `{files[], entries?, unpacked_bytes?, path?}`.
A terminal outcome is **repeated** every report until the job leaves the document,
so a lost frame or a gateway store error retries by itself.

The gateway (`RecordTransferReport`) accepts an entry only for a **running** job
that names this server as its reporting server; an unknown, finished or foreign job
is dropped, except the late-done case of [§12](#12-ingest-jobs-progress-and-history). A report beyond 1024 jobs or
64 list results is `400 agent.transfer_report_invalid` (a bad WebSocket frame is
skipped and the stream continues); a store failure is `500
agent.transfer_report_failed` (on the WebSocket it is logged and the stream goes on); success answers `{"accepted":true,"server_id":...}`.
Error codes and messages from an agent are clamped (128 and 512 bytes, on a rune
boundary) and a result is stored only up to 1 MiB.

## 9. The storage listener

Bytes never travel in the document. The storage agent runs an HTTP **listener** for
uploads on `storage_listen:storage_listen_port`. It serves two routes:
`GET /v1/uploads/{job}` (status: `{files:[{rel_path, received_bytes, complete}],
state, error_code?}` with state `receiving`, `finalizing`, `done` or `failed`) and
`PUT /v1/uploads/{job}/files/{index}?offset=N`; it serves a third route,
`GET` and `HEAD /v1/copies/{job}/files/{index}`, to copy targets ([§16](#16-copy-jobs)).
Every upload request carries the session
secret as a bearer token; the agent compares its SHA-256 with the hash from the
document in constant time, answering `404 upload.session_unknown` for a job that is
not in its document and `401 upload.unauthorized` for a wrong secret, and reveals
no other state before the secret is checked.

**Transport rule.** The listener decides per accepted connection. When the agent
has loaded its gateway-issued server leaf (`cert_dir`), every new connection is
served **TLS** (minimum 1.2) from that leaf, and a leaf that arrives later switches
new connections to TLS without a rebind (`ReloadCert`). Without a leaf it serves
**plaintext only to peers where both the local and the remote address are in the
NetBird range `100.64.0.0/10`, or both are loopback**, and closes every other
connection at once. The gateway mirrors the rule when it picks where to dial
(`storageDialAddress`): the server's NetBird address when it has one, else its
effective LAN address, and plaintext only to a mesh or loopback address; otherwise
`409 storage.no_secure_path`. A TLS target is verified against the system roots
plus the gateway's CA bundle, for the server's certificate domain. No transport
reads a proxy from the environment.

**Access policy.** The NetBird access policy of the server
(`op-gw-access-<id>`) opens the listener's port while the role is effective, so
the gateway can reach it ([Networking & Mesh §4](networking-mesh.md#4-peers-groups-and-policies)).
A copy target reaches it over the mesh through the separate family `op-gw-storage-<id>`
([§16](#16-copy-jobs), [Networking & Mesh §13](networking-mesh.md#13-storage-copy-policies-op-gw-storage)).
A capabilities report that changes the port reconciles the policy in the
background, so an upload does not wait for the periodic reconcile.

**Timeouts.** There is deliberately no overall read or write timeout: a chunk may
take minutes on a slow link. The header read is 10 s, an idle connection 60 s, and
a request **body** that stops flowing is cut after 60 s (the deadline is re-armed on
every read).

## 10. Chunked uploads

An upload sends the files of a package from the browser through the gateway to the
agent's listener ([ADR-134](../09-architecture-decisions.md#adr-134--upload-bytes-stream-chunk-by-chunk-through-the-gateway-to-a-per-session-secret-storage-listener-and-are-never-stored-there)).
The gateway holds at most one chunk in flight per request and **stores nothing**.

1. **Create.** `POST /api/portal/storage-servers/{id}/uploads` takes `{kind,
   category, name, version, archive_format, files:[{rel_path, size,
   expected_sha256}]}` (the request is validated like the agent validates it; a
   file is 1 byte to 1 TiB, `expected_sha256` is 64 lowercase hex digits and
   optional) and answers `201 {job_id, package_id, chunk_bytes, files}`. The gateway
   first checks that the role is effective with a directory for the kind (`409
   storage.dir_not_configured`), that the listener is listening (`502
   storage.agent_unreachable`), that the newest telemetry sample of the last 10
   minutes naming the target directory has the bytes plus a margin free
   (`storage.space_unknown`, `storage.space_insufficient`; margin `max(1 GiB,
   bytes/50)`) and that it has a secure path to the listener. It then writes the
   `ingesting` package and a **running** `upload` job, seals a fresh session secret
   and pushes the document. The browser never sees the secret.
2. **Send.** The browser sends each file **sequentially**, in chunks of at most
   `chunk_bytes` (8 MiB), as `PUT .../uploads/{job}/files/{index}?offset=N` with a
   `Content-Length`. The gateway relays the body as it arrives without buffering,
   and answers the listener's `{received_bytes, complete}`. The offset must equal
   the bytes the agent already holds (`409 upload.offset_mismatch`, with
   `received_bytes` to resume from); an exact re-send of the last chunk after a lost
   answer is answered without writing; a chunk beyond the file's size is `409
   upload.size_exceeded`, a body over 8 MiB `413 upload.chunk_too_large`, a full
   volume `507 upload.no_space`.
3. **Resume.** `GET .../uploads/{job}` relays the agent's status document. The
   browser engine (`api/storageUpload.ts`) retries transient failures with a backoff
   of 1 s doubling to 30 s (`Retry-After` wins), at most 10 attempts in a row, and
   re-reads the status after an offset mismatch.

**Durability.** The agent writes each file into `.staging/<job>/files/<index>`
(flat and index-named, so no `rel_path` can collide) through an append-only file
whose **SHA-256 state is checkpointed** with the byte offset after every chunk
(`internal/resumable`). A restart reopens the file, truncates it to the checkpoint
and carries on, and the final hash equals a single pass over the whole file. The
agent reserves the free space it still needs per volume and fails closed when it
cannot tell.

**Finalize.** When every file is complete the session verifies (a file's hash
against its `expected_sha256` fails the session at once, `upload.hash_mismatch`; a
binary archive is inspected completely, [§14](#14-archive-compatibility)) and
**installs**: under one server-wide install lock the agent writes `intent.json` into
the staging directory durably, renames the files into the layout and writes the
manifest, and removes the staging. An interrupted install is **recovered** from the
intent on the next start (destinations that match by size and SHA-256 are adopted,
nothing is asked for again), and a job that leaves the document has its partial
install undone through the same intent. A failure moves back what it moved.

**Outcome check.** A done report is checked against the job's snapshot before the
package becomes `ready` (R29): exactly the snapshot's files with their sizes, a
lowercase hex SHA-256 each, equal to the expected one where the snapshot has one.
A mismatch fails the job with `upload.result_mismatch`, but the agent has already
installed the files, so the package becomes `deleting` behind a new `storage_delete`
job and **the agent removes it** (R30); the delete outcome removes the row, or
restores `failed` with the code if the delete fails. A `ready` binary also keeps the
archive's entry listing and unpacked size.

**Relay failures.** The gateway relays the listener's codes verbatim in the error
envelope (`error.code`, plus top-level `code`, `received_bytes`, `error_code`): a
`404 upload.session_unknown` (the agent has not applied the document yet) is `409
storage.upload_pending` with `Retry-After: 1`; the listener's 400, 409, 413 and 507
keep their status; its 500 `upload.io_failed` and 401 `upload.unauthorized` become
502 with the same code (a 401 from a portal route would read as a lost session);
no answer at all is `502 storage.agent_unreachable`; an answer without a code is
`502 storage.agent_bad_response`. The relay is **per-read deadlined**: the
gateway's 30 s whole-request timeouts are lifted for this route only, the body read
deadline is re-armed before every read (60 s), and a browser body that stalls or
breaks is `408 storage.chunk_incomplete`, told apart from a listener failure. A
missing `Content-Length` is `411 storage.length_required`.

**Deployment.** The bundled nginx has a dedicated location for the route
(`client_max_body_size 9m`, `proxy_request_buffering off`), see
[Deployment View](../07-deployment-view.md).

## 11. Hugging Face import

The storage **agent** lists and downloads; the gateway only puts requests into the
transfer document and the token never leaves the storage server (it is read from the
environment variable named by `storage_hf_token_env` at every request and sent only
to the endpoint's host).

**Listing.** `POST .../hf/listings` takes `{repo, revision}` (`[owner/]name`;
revision defaults to `main`; anything outside Hugging Face's alphabet is `400
storage.hf_invalid_repo`; the role must be effective with a models directory) and
answers `201` with a listing `{request_id, state, repo, revision, commit, error_code,
files[], truncated}`, `state` being `pending`, `ready` or `failed`. The request is
cached **in the gateway's memory** for 5 minutes and put into the server's
document; the agent resolves the revision to a commit and lists the tree at that
commit through the paginated tree API (at most 2000 files, then `truncated`). The
browser polls `GET .../hf/listings/{rid}` (`no-store`) for the result; a failed
listing is final and a retry is a new request. At most 8 listings per server are
pending, 64 are cached overall, and answered listings are bounded per server (4)
and by memory (32 MiB); an unknown or expired listing is `410
storage.hf_listing_expired`, a pending or failed one at import time `409
storage.hf_listing_not_ready`, too many `429 storage.hf_listing_limit`. A failed
listing keeps one of `hf.invalid_repo`, `hf.invalid_request`, `hf.not_found`,
`hf.unauthorized`, `hf.rate_limited`, `hf.unavailable` or `hf.bad_response`; the
gateway validates a result (a full commit id, at most 2000 distinct well-formed
files, an LFS SHA-256 or a git blob id each) and fails an unusable one as
`hf.bad_response`. A file is `importable` only if its repository path is a valid
package `rel_path` (`.gitattributes`, for example, is not).

**Import.** `POST .../hf/imports` takes `{request_id, category, name, paths[]}`
(`201` with the job; the request is limited to 4 MiB, `400 storage.hf_import_invalid`
names a violated field) and imports the chosen files of a **ready** listing as a
model: each file keeps its repository path as `rel_path`, the package records the
repository and the **commit** (not the revision), and the volume must hold the files
plus the bytes of this server's queued and running imports plus the margin. The job
is **queued**; the server releases queued imports oldest first while the running
ones are below the server's cap (`storage_max_concurrent_transfers`; uploads never
count and never queue). The agent downloads each file with `Range` resume (a `206`
continues, a `200` starts over), checkpointing the hash state like an upload,
retrying with a backoff.

**Verification.** An LFS file is checked against its LFS SHA-256, a non-LFS file
against its git blob id (SHA-1 over `blob <size>\0` plus the content) and the size
bound; a mismatch is `hf.hash_mismatch` or `hf.size_mismatch`. The done report is
then checked against the snapshot like an upload's (the expected hashes are the
listing's LFS hashes; a mismatch is `hf.result_mismatch`, with the same agent-side
removal). Install is the same intent-and-rename path as an upload.

**Residuals (accepted).** The endpoint is trusted configuration.
- A redirect may target **any host** (also a loopback or link-local one) and is
  followed up to 10 times, refused only when it leaves https; it is followed
  **without the Authorization header** once the host differs. A download is bounded
  by the listed size and verified by hash before anything enters the layout; a
  listing JSON served by a redirect target could be reported, and it only carries
  names, sizes and ids.
- The `Link` header of a tree page is resolved against the **pre-redirect** URL, and
  a next page on another scheme or host than the endpoint is refused. A mirror that
  passes an upstream `Link` through (pointing at the original host) is therefore
  unsupported for repositories longer than one page.

## 12. Ingest jobs, progress and history

A job is a row of `storage_jobs`: `kind` is `upload`, `hf_import`, `storage_delete` or
`copy` today, `state` is `queued`, `running`, `done`, `failed` or
`cancelled`. The row carries the **package snapshot** (the package as it was when
the job was created), so the document is derived from the job alone and the history
survives the package. `GET /api/portal/storage-servers/{id}/jobs?active=1&limit=N`
(manage gate; `limit` default 50, at most 500, a bad value `400
storage.invalid_limit`) lists the jobs of the server newest first, each with
`id`, `kind`, `state`, `initiated_by(_name)`, `source_server_id`,
`target_server_id`, `package_id`, `error_code`, `error_message`, `package` (the
snapshot), `bytes_total`, `created_at`, `started_at`, `finished_at` and, while
running, `progress`. A server's list holds the jobs whose source or target it is; a copy
job is listed on both.

**Progress** is volatile: the gateway keeps the newest report of each running job
in a registry in memory (`phase`, `bytes_done`, `bytes_total`, `rate_bps`,
`eta_seconds` derived from the rate and null while the rate is zero,
`current_file`, `updated_at`, each bounded) and overlays it on the list. Only the
outcome is persisted. An entry is dropped when its job reaches a terminal report or
is cancelled, and pruned an hour after its last report.

**History is never pruned automatically.** The job rows, with their snapshots, are
the audit trail; the table has no foreign keys so it outlives packages and servers.

**Cancel.** `POST /api/portal/storage-jobs/{job}/cancel` (manage gate on the job's
server, for a copy the gate of [§16](#16-copy-jobs); `204`; `409 storage.job_finished` for a finished job) finishes a queued or
running job as `cancelled` and acts on the package (R27): an `ingesting` package of
an upload or import becomes `failed` with `job.cancelled`, a `deleting` package
returns to the state its delete recorded (judged against the last inventory, or
`failed` for a rejected upload), a freed import slot starts the next queued import,
and the document is pushed, so the agent drops the job, removes its staging and
undoes a partial install.

**Late done reports (R31).** If the agent finishes an upload or import **after** the
job was cancelled or failed by the sweeper (`job.agent_silent`, `upload.expired`),
its done report removes nothing by itself: the files are on disk but were never
verified or catalogued. The gateway creates one `storage_delete` job for it (its id
derived from the ingest job's id, so it is created once however often the agent
repeats the report, also across restarts) and marks the package `deleting` with
`job.cancelled_installed`; a failed delete restores `failed` with that code and the
name stays blocked until a delete through the agent succeeds. A cancel or sweep that
lands while a done outcome is being recorded takes the same path.

**The sweeper** runs every 30 s and fails a **running** job whose newest sign of
life is old: an agent-driven job (`hf_import`, `storage_delete`, `copy`) 10 minutes after
its start or last report (`job.agent_silent`), an `upload` 24 hours after its start
or its last relayed chunk (`upload.expired`; uploads are not judged by reports). The
silence is measured from **at least the gateway process start**, so a gateway
restart is never read as agent silence (R20). The sweep also releases queued imports
and drops expired listings.

## 13. Drift

The agent rebuilds its on-disk inventory from its manifests **at start and every
5 minutes**: per package every catalogued file with its size, `-1` for a file that
is missing or not a regular file. It attaches the inventory to the telemetry sample
when it **changed**, and again with the periodic system report and after every
(re)connect. The gateway keeps the newest inventory of each server in memory and
judges the `ready` and `missing` packages against it: every catalogued file present
with the catalogued size is `ready`, anything else `missing` (`package.files_missing`).
A `missing` package is not copyable ([§16](#16-copy-jobs)) until it is deleted or its files
return, and the next inventory returns it to `ready`. Packages in another state are
changing and are left alone; an inventory id the catalog does not know is ignored.
A gateway restart with **no inventory yet** keeps the packages as they are: nothing
is judged until the agent reports. A package that leaves `deleting` without being
deleted is judged against the last inventory at once (no inventory: `missing` until
the next one). **Orphan packages** (R28), an `ingesting` or `deleting` package with
no queued or running job, are deletable like a `missing` one; creation writes the
job before its package for exactly this reason.

## 14. Archive compatibility

A binary is one archive, `zip` or `tar.gz`. The agent inspects it completely
(`internal/pkgfmt`): every entry is validated, every file streamed through a
size-capped reader that computes SHA-256 and CRC-32 (header sizes are never
trusted), symlinks, special files, unsafe paths and duplicates are refused, at most
10 000 entries and 32 GiB unpacked. The verdict does not depend on the host OS.
Packaging with a normal `zip`, `tar.exe -a` or `tar czf` works. Three deviations
matter in practice:

- A ZIP **root entry** (`./`) that is a pure empty directory is accepted, which is
  what `bsdtar` and Windows `tar.exe -a` write; a root entry that carries data is
  refused (R17).
- Refused ZIP shapes: `bsdtar` writing to stdout (zero padding after the end of
  central directory record), Info-ZIP `zip -fz -` (malformed offsets), and Stored
  entries with a data descriptor whose content contains the descriptor signature
  `PK\x07\x08`.
- A `tar.gz` may carry up to 1 MiB of zero padding after the end marker, nothing
  else.

## 15. Runtime state and the single gateway process

The storage state that is **not** in the store lives in the memory of the one
gateway process (R32): the Hugging Face listing cache, the relayed-chunk times of
uploads (the upload sweeper's measure), the last inventory of each server, the live
progress registry, the process start the sweeper measures silence from, the last
capability digest and access-policy port per server, the last good derivation of each running copy and when its
current run of failures began (with the opened copy secret, never logged), and the mutex that serializes
catalog changes and the import queue (`catalogMu`). The gateway is deliberately
deployed with `replicas: 1` (the shipped Kubernetes manifest requires it, also
for the peer identity of its mesh sidecar); a second replica would drop a
listing result that lands on another process and break the import cap. High
availability would have to move this state into the store.

## 16. Copy jobs

A copy job brings one `ready` package of a storage server onto an AI server. The
**target pulls** ([ADR-135](../09-architecture-decisions.md#adr-135--the-copy-target-pulls-under-a-per-job-secret-bound-to-package-requester-and-expiry-verifies-against-the-gateway-catalog-stages-inside-the-install-dir-and-renames-atomically)):
the gateway only decides, hands both agents their halves of the transfer document
([§8](#8-the-transfer-document-and-reports)) and records what they report; the bytes go
from the storage listener to the target and never through the gateway.

### 16.1 Creating copies

- `GET /api/portal/storage-servers/{id}/packages/{pkg}/copy-targets` answers
  `{"data":[{server_id, name, eligible, reason?, fits?, free_bytes?, required_bytes?}]}`:
  every AI server the caller manages (`authorizeServer`) except the source, with the
  verdict below.
- `POST /api/portal/storage-servers/{id}/packages/{pkg}/copies` takes
  `{"target_server_ids":[...]}` (1 to 32 distinct safe segments, else `400
  storage.copy_invalid`) and answers `200 {"data":[{target_server_id, job?, error_code?}]}`,
  one result per target in request order: the queued job, or the code the target was
  refused with. Targets are independent: one refusal or store failure
  (`storage.copy_failed`) leaves the others queued.

**Authorization.** The source must be catalog-visible to the caller
(`authorizeStorageCatalog`, the read gate of [§2](#2-rights); else `404 server.not_found`),
the package must belong to it and be `ready` (a `missing`, `ingesting`, `failed` or
`deleting` one, or a binary whose entry manifest is unreadable, is `409
storage.package_not_ready`; another server's package is `404 storage.package_not_found`),
and every target must pass `authorizeServer` (an `ai`-role server the caller manages).
A target that fails it, does not exist, lacks the `ai` role or is the source itself
answers `server.not_found` as **its** result code, not a request error. A caller with
only the viewer tier can therefore see the catalog and start a copy onto a server they
manage; that is deliberate, the right to copy is the right to write to the target.
The job records the initiating user.

**Verdict per target**, in this order, each the `reason` of `copy-targets` and the
result `error_code` of `copies`:

| Code | Meaning |
|---|---|
| `copy.target_not_configured` | The target's agent did not declare `storage_target`, or reported no install directory |
| `copy.kind_not_configured` | It has no install directory for the package's kind (`install_binaries` for a binary, `install_models` for a model) |
| `copy.already_running` | A queued or running copy of this package onto this target exists (also re-checked under the catalog lock at insert time) |
| `copy.no_network_path` | No allowed path ([§16.3](#163-network-path-and-transport)) |
| `copy.space_unknown` | No disk sample of the last 10 minutes names the install directory's kind |
| `copy.space_insufficient` | The newest such sample's free bytes are below `size + unpacked bytes + margin` (margin `max(1 GiB, bytes/50)` of that sum) |

Nothing here refuses an identical package that is already installed: that is found by
the target at admission (`install.target_exists`, [§16.4](#164-the-target-pulls-verifies-and-installs)).

**The job** is a queued `storage_jobs` row of kind `copy` with `source_server_id`,
`target_server_id`, the initiating user, `bytes_total` = the package's archive or file
size, a fresh 32-byte secret sealed like an upload's and a **package snapshot**. The
snapshot is the package as it was then; a binary also carries its archive `entries`
listing and `unpacked_bytes` (R34), and both agents' entries are built from the snapshot,
never from the live package row, so the package changing later cannot change a running
copy. Creating the job first runs the storage policy pass
([§16.6](#166-the-netbird-path)) and then releases the queued jobs of the source and every
target.

### 16.2 Queueing, grants and expiry

A queued copy is **released** to `running` oldest first while **both** the source's
running Hugging Face imports plus running copies are below the source's
`max_concurrent_transfers` (the `storage` capability block, default 2) **and** the
target's running copies are below the target's own (the `install` block, default 2). The
release runs on creation, on every outcome and cancel, and in the sweeper, under the
catalog lock with a conditional `queued` to `running` transition, so two releases never
start one job twice nor exceed a cap. Releasing sets `expires_at = release + 24 h`
(`CopyGrantTTL`). A `queued` report from the target (it holds more entries than its local
cap runs, R35) only updates live progress and counts as a sign of life; it never changes
the job's state.

A running copy appears in two documents:

- the **storage server's** `grants[]` entry: job id, package id, the gateway manifest
  (files with sizes and SHA-256), `requester_addrs` (the addresses the target will
  connect from), the SHA-256 of the secret and the expiry; and
- the **target's** `target.copies[]` entry ([§8](#8-the-transfer-document-and-reports)):
  the manifest, the source endpoint, the plaintext secret and the expiry.

**The storage listener serves a grant** on `GET`/`HEAD /v1/copies/{job}/files/{index}`
(`internal/storage/serve.go`). The checks run in this order and no byte is written before
all of them pass:

| # | Check | Refusal |
|---|---|---|
| 1 | The job is a grant of the current document | `404 copy.grant_unknown` |
| 2 | The grant has not expired | `410 copy.grant_expired` |
| 3 | The bearer's SHA-256 equals `secret_sha256`, compared in constant time | `401 copy.unauthorized` |
| 4 | The remote IP is one of `requester_addrs` | `403 copy.source_refused` |
| 5 | The file index is inside the manifest | `404 copy.file_unknown` |
| 6 | The package's local manifest exists and the file still has the grant's size and SHA-256 | `409 copy.source_changed` (an unreadable manifest is `500 copy.io_failed`) |

Step 6 trusts the file's recorded SHA-256 only while its size and mtime equal the local
manifest's; otherwise the file is **re-hashed before serving**. That hash is memoized by
`(path, size, mtime)` and single-flight (R37), so several requests, or the retries of one
target, share one pass over the file; a running rehash outlives its first requester, so a
retry finds it. It is the only check that can take long, which is why the target treats its
30 s header timeout as retryable. The response is a single range
(`bytes=N-` or `bytes=N-M`; anything else serves the whole file, a start beyond the end is
`416 copy.range_invalid`) with `Accept-Ranges: bytes` and `Cache-Control: no-store`. A grant
that leaves the document aborts the responses in flight on it (the connection is cut, so the
client sees a short body); expiry is not re-checked mid-stream. `storage_max_transfer_mbps`
paces the body ([§4](#4-agent-directories)). The sweeper fails a running copy whose
`expires_at` has passed with `copy.grant_expired`.

### 16.3 Network path and transport

The gateway picks the path per job (`copyNetworkPath`), mesh first:

1. **Mesh**, when both servers are NetBird-enabled with a tracking group and a known mesh
   address: the host is the source's `netbird_ip`, the requester the target's.
2. **LAN**, otherwise: the host is the source's effective LAN address (the `LANResolutionOf`
   rule of [Networking & Mesh §12](networking-mesh.md#12-rpc-cluster-policies-op-gw-rpc), or its
   domain), the requester addresses are the target's `LANResolutionOf(...).IdentityIPs`. It is
   allowed **only when the listener serves TLS, or the host and every requester address are
   loopback**.
3. Anything else, a listener that is not listening, or a TLS listener without a certificate
   row for the source is `copy.no_network_path`.

The path is derived again on every document, so an address that heals is picked up. For a
TLS listener the entry carries the certificate domain as `server_name`.

The **target refuses independently**: plaintext only to a mesh (`100.64.0.0/10`) or
loopback address (`copy.plaintext_refused`), however the gateway's document says. TLS is
verified against the agent's trust store (`trust.Store.ClientTLSConfig`: system roots plus
the gateway's CA bundle) with `ServerName` set to the entry's `server_name`; this check
ignores `tls_insecure`, so a storage copy always verifies the storage server's certificate
([Certificates & TLS §8](certificates-tls.md#8-ca-trusting-outbound-transport-server-agent)).
A verification failure is terminal, `copy.tls_verify_failed`. The client follows no
redirect (it would bypass the plaintext rule and forward the secret) and reads no proxy
from the environment. The storage listener's own transport rule is
[§9](#9-the-storage-listener).

**Derivation grace (R41).** A derivation can fail on a reported value that may heal (no
network path, an unopenable secret). For each running copy the gateway keeps the last good
derivation in memory (path with requester addresses, and the opened secret). While a fresh
derivation fails it keeps delivering the last good one, and the sweeper fails the job with
`copy.no_network_path` or `copy.secret_unavailable` only once the failure has lasted
`CopyDerivationGrace` = 5 minutes (the agent's retry budget), measured from the first
failure seen by this process. A gateway that restarted has no last good derivation: the
documents of the affected servers are then **held** (`503 transfers.copy_derivation_pending`)
for the same grace instead of omitting the copy, because an agent that receives a document
without it deletes the copy's staging. A permanent condition (a server deleted, an
unreadable snapshot, no expiry) fails the job at once. A derivation that heals pushes both
agents' documents. A sweeper also fails an active copy whose source or target no longer
exists (`job.server_deleted`) and a queued or running copy whose source lost the `storage`
role or whose target lost the `ai` role (`server.not_found`).

### 16.4 The target pulls, verifies and installs

`server-agent/internal/install` is the target side (a `transfer.Consumer`). Everything it
writes is below its configured install directories, through an `os.Root`; staging is
`<install_dir>/.staging/<job-id>/` and the final path is **computed by the agent** from its
config and validated segments, never received: `<install_binaries_dir>/<name>/<version>/`
for a binary, `<install_models_dir>/<category>/<name>/` for a model.

1. **Admission.** A new entry is validated (kind, ids, a non-empty manifest of lowercase hex
   SHA-256s, no duplicate or nested `rel_path` compared case-insensitively, a binary with
   exactly one archive of a known format and a readable entry listing, the source port).
   The final path must not exist (`install.target_exists`, an existing path is never
   overwritten, whatever it holds) and the volume must hold the missing bytes plus the
   unpacked size: the agent reserves the **padded** need (`diskspace.SafetyMargin`) per
   job before writing and fails closed (`install.no_space`, or `install.space_unknown` when
   the free space cannot be read). A refused job is reported `failed` and its staging
   removed. At most `storage_max_concurrent_transfers` admitted jobs run; the rest report
   `queued`. A copy without a secret (the sealed cache could not be opened,
   [§8](#8-the-transfer-document-and-reports)) is not runnable and waits for the document
   that carries it.
2. **Pull.** Each manifest file is pulled in order, **resumably**, into
   `.staging/<job>/files/<index>` (a model, index-named like uploads, R38) or
   `.staging/<job>/archive.<zip|tar.gz>` (a binary), through an append-only file whose
   SHA-256 state is checkpointed every 64 MiB and at the end of each request
   (`internal/resumable`). A restart continues from the checkpoint with a `Range` request; a
   file already staged to its full size goes straight to verification. The bearer is the
   job's secret. Timeouts: dial 10 s, TLS handshake 10 s, response header 30 s, a body that
   stops flowing 60 s.
3. **Verify.** Each file's SHA-256 is compared with the **gateway manifest** in the
   document, never with a value the storage agent reports (`copy.hash_mismatch`, the staged
   file is discarded; `copy.size_mismatch` for more or fewer bytes than the manifest).
4. **Extract or assemble.** A binary's archive is inspected and extracted again by
   `pkgfmt.Extract` (the same walk and refusal rules as at ingest, [§14](#14-archive-compatibility))
   into `.staging/<job>/tree` through an `os.Root` anchored there, requiring **exactly** the
   entry listing in the document: same paths, kinds, executable bits, and for every file the
   same size and SHA-256 (`archive.listing_mismatch`, or the ingest refusals
   `archive.format`, `archive.corrupt`, `archive.symlink`, `archive.special_file`,
   `archive.unsafe_path`, `archive.duplicate`, `archive.too_many_entries`,
   `archive.too_large`). Files are created with `O_EXCL`, links never, an executable entry
   `0755`, every other file and a model's files `0644`. Extraction is cancellable. A model's
   verified files are renamed into the `rel_path` tree.
5. **Rename.** Under one lock the agent re-checks that the final path is absent, creates its
   parent and renames the tree onto it, so a package becomes visible at its final path only
   after **every** file matched the manifest, and in one step. The report is then `done` with
   `result {path, files}`. A cancel that arrives during the rename moves the tree back.

Phases reported upward: `queued`, `transferring`, `verifying`, `extracting` (binary),
`installing`, then `done`, `failed` or `cancelled`. Retries: a connection error, a `5xx`, a
header timeout and `404 copy.grant_unknown` (the storage agent has not applied the grant yet,
the NetBird policy is not in force yet) are retried with a backoff of 2 s doubling to 30 s,
until 5 minutes have passed **without progress**, then `copy.source_unreachable`. Terminal on
the first answer: `401` and `403` and any other `4xx` (`copy.refused`), `410`
(`copy.grant_expired`), `409` and `416` (`copy.source_changed`), a certificate failure, an
oversized body. A job whose pull yields a malformed answer is `copy.bad_response`; a local
I/O failure `copy.io_failed`; a job the agent cannot admit `copy.invalid_job`; a copy
without a secret that cannot wait `copy.secret_missing`.

**Reservation and recovery.** The reservation shrinks as files are staged and is dropped
before the rename. A finished job (done or failed) removes its staging at once; a job that
**leaves the document** (cancelled, a failure recorded, the package deleted) has its worker
stopped, then its staging removed and its reservation released. On start, the **first**
document removes only staging directories of jobs no longer in it, and jobs still in it
resume from their staged bytes. A failed or cancelled copy leaves nothing outside
`.staging`. One window is documented as accepted: an agent that crashes after the rename but
before it reported leaves the package installed, and the retry of the same job sees its own
result as `install.target_exists`; recognizing it needs the install ledger, which is not built
([§18](#18-planned-and-not-built)).

### 16.5 Outcomes, cancel and progress

**Outcome.** The gateway accepts a copy report only from the job's **target**
(`StorageJobReportedBy`). A `done` outcome is checked against the snapshot before it is
recorded (defence in depth, nothing else in a report is trusted): a non-empty installed
path of at most 4096 bytes, and the installed files. A model installs exactly the
snapshot's files (path, size, SHA-256); a binary installs the files its archive manifest
lists, compared by path and size and by SHA-256 where the manifest has one. A mismatch fails
the job with `copy.result_invalid`; since there is no install ledger the files stay on the
target and an operator removes them. The stored result is `{path, files}` only, whatever the
agent sent. A failure outcome keeps the agent's code (clamped, [§8](#8-the-transfer-document-and-reports)).

**Cancel.** `POST /api/portal/storage-jobs/{job}/cancel` for a copy is admitted for the
**source's storage manager** (`authorizeStorageManage` on the source) **or** any caller who
passes `authorizeServer` on the **target**; anyone else gets the source's error (`404`, or
`403 storage.manage_forbidden` for a viewer). The job becomes `cancelled`, both documents
are pushed, so the target stops its worker and deletes its staging and the storage agent
drops the grant (and cuts responses in flight), and the freed slots release queued jobs of
both servers. Deleting the package cancels its queued and running copies with
`copy.package_deleted`.

**Progress and lists.** `GET /api/portal/servers/{id}/storage-jobs` (`active=1`, `limit` as in
[§12](#12-ingest-jobs-progress-and-history), gate `authorizeServer`, so whoever sees the AI
server sees the copies onto it) lists the copy jobs **onto** a server; a storage server's
own list also holds the copies it is the source of. The portal's **Kopieren** dialog
(`CopyPackageDialog`, opened from the catalog of a ready package) lists the targets with their
verdicts and queues the copies; the target server's job section shows them with live progress,
and a copy job is a "Kopier-Job" in both lists.

**Server-scope job reduction (R44).** A caller who manages the target but cannot see the
source's catalog gets a reduced job in the server-scope list: `id`, `kind`, `state`,
`progress`, `error_code` (not the free-text message, which may name an address or path),
timestamps, `initiated_by`, the target id, `bytes_total` and the package's
`kind`, `category`, `name` and `version` are kept; `source_server_id` is blank and the
snapshot's files, hashes, Hugging Face origin and archive manifest are dropped, because they
are storage-side data. A caller who can see the source gets the full job. The current file
name in the live progress is kept (it lands in the target's own install directory).

### 16.6 The NetBird path

Under deny-by-default a copy over the mesh needs a rule from the target to the storage
listener's port. The gateway manages it as its own policy family, `op-gw-storage-<storage
server id>`, for the copies on the mesh path that are queued, running, or **started** and
finished less than `StorageCopyPolicyLinger` = 24 h ago (R42): consecutive copies then do not
each wait for a reconcile. A copy cancelled while still queued never used the path and does
not linger. The pass runs synchronously when copies are created (before they are released, so
the rule exists before the target first connects), in the fleet pass, and in the background
when a storage server's capability digest changes (the listener coming up, a port or TLS
change, R43). While a copy's fresh derivation fails, its last good mesh derivation stands in
for up to the 5-minute grace, so a blip does not delete the rule under a running copy. The
family never touches `op-gw-access-` or `op-gw-rpc-` policies, nor they its policies; see
[Networking & Mesh §13](networking-mesh.md#13-storage-copy-policies-op-gw-storage) and
[ADR-136](../09-architecture-decisions.md#adr-136--storage-copy-reachability-is-a-gateway-managed-netbird-family-with-a-24-h-linger).
On a LAN path the operator's firewall must allow the port.

## 17. Error codes

Codes that appear on copy jobs, in `copy-targets` and `copies` results, or as HTTP
errors of the routes above. The listener's HTTP status is given where it answers one.

| Code | Where | Meaning |
|---|---|---|
| `storage.copy_invalid` (400) | `copies` | The request fails validation (the message names the field) |
| `storage.package_not_ready` (409) | `copy-targets`, `copies`; also a per-target result | The package is not `ready` or its manifest is unreadable |
| `storage.copy_failed` | `copies` per target, and the route's default code | A store error for this target |
| `server.not_found` | per-target result, sweeper, cancel | The target is not one the caller may copy onto, or a server lost its role |
| `copy.target_not_configured`, `copy.kind_not_configured`, `copy.already_running`, `copy.no_network_path`, `copy.space_unknown`, `copy.space_insufficient` | verdict | [§16.1](#161-creating-copies) |
| `copy.grant_unknown` (404), `copy.grant_expired` (410), `copy.unauthorized` (401), `copy.source_refused` (403), `copy.file_unknown` (404), `copy.source_changed` (409), `copy.range_invalid` (416), `copy.io_failed` (500) | storage listener | [§16.2](#162-queueing-grants-and-expiry) |
| `copy.grant_expired` | job error | The copy ran past its 24 h grant (gateway) or the listener answered 410 (target) |
| `copy.refused`, `copy.source_changed`, `copy.source_unreachable`, `copy.plaintext_refused`, `copy.tls_verify_failed`, `copy.size_mismatch`, `copy.hash_mismatch`, `copy.bad_response`, `copy.secret_missing`, `copy.invalid_job`, `copy.io_failed`, `copy.kind_not_configured` | job error (target) | [§16.4](#164-the-target-pulls-verifies-and-installs) |
| `install.target_exists`, `install.no_space`, `install.space_unknown`, `install.record_failed` | job error (target) | The final path exists; the volume is too full or cannot be read; the install could not be recorded (the package is moved back into staging) |
| `archive.format`, `archive.corrupt`, `archive.symlink`, `archive.special_file`, `archive.unsafe_path`, `archive.duplicate`, `archive.too_many_entries`, `archive.too_large`, `archive.listing_mismatch` | job error (target) | The archive is refused at extraction, or differs from the listing |
| `copy.package_deleted` | job (`cancelled`) | The package was deleted |
| `copy.secret_unavailable`, `copy.no_network_path` | job error (gateway) | A derivation failure outlasted the 5-minute grace |
| `copy.result_invalid` | job error (gateway) | The done report does not match the snapshot |
| `job.agent_silent`, `job.server_deleted`, `job.snapshot_invalid` | job error (gateway) | No report for 10 minutes; a server is gone; the snapshot is unreadable |
| `transfers.agent_features_pending`, `transfers.copy_derivation_pending` (503, `Retry-After: 1`) | `GET /api/agent/v1/transfers` | The document is held ([§8](#8-the-transfer-document-and-reports)) |

## 18. Planned and not built

The feature is intended to continue with an **install ledger** on the install side of a
server (a record of what was installed with the hashes of its files, an installed-package
deletion job `installed_delete`, and the installed-binary allowlist that lets a runtime start
a copied binary only after an opt-in and a hash check). None of this exists: nothing writes
the ledger (the installer's record hook is empty), nothing creates `installed_delete` jobs,
and a copied binary is not known to the runtime. Until then a copy is not recognised as
"already present" (an installed package answers `install.target_exists`), an installed
package is removed by the operator on the target, and a crash between the rename and the
done report leaves a false `install.target_exists` for that job. This document makes no
statement about the behaviour of the unbuilt parts.

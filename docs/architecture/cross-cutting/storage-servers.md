# Storage Servers: Roles, Rights, Catalog, Transfers and Disk Telemetry

A server can carry the role `storage` beside (or instead of) `ai`, the management
right for it is separate from the right to manage AI servers, a resource group can
grant storage access independently of routing, and the ServerAgent reports the
volumes behind its storage and install directories. On top of that the gateway
keeps a **catalog** of the packages (binaries and models) on each storage server and
the agent of a storage server stores them: files arrive through a **chunked browser
upload** or a **Hugging Face import**, both driven by a per-agent **transfer
document** that the agent reports against. This document describes what exists
today. Copying between servers and installing onto a server do not exist yet; see
[§16](#16-planned-and-not-built) for the boundary.

Decision records: [ADR-131](../09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule)
(roles and the infrastructure rule),
[ADR-132](../09-architecture-decisions.md#adr-132--storage-access-provisions-are-a-separate-set-and-never-grant-routing)
(storage-access provisions),
[ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)
(jobs are desired state, results are reported upward) and
[ADR-134](../09-architecture-decisions.md#adr-134--upload-bytes-stream-chunk-by-chunk-through-the-gateway-to-a-per-session-secret-storage-listener-and-are-never-stored-there)
(upload bytes stream through the gateway and are never stored there).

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
a relative path is a startup error. The two `install_*` directories only drive
disk telemetry in this phase. The two `storage_*` directories also switch on the
**storage role** of the agent (`storage.New` in `server-agent/internal/storage`):
with either one set the agent opens it, keeps the packages in it and starts the
listener ([§9](#9-the-storage-listener)). If the role fails to start the agent logs
it and carries on with its other roles.

Six more keys configure the role. They too resolve from the file and the
environment only (no flag form):

| Config key | Env | Meaning | Default |
|---|---|---|---|
| `storage_listen` | `OP_AGENT_STORAGE_LISTEN` | Bind host of the storage listener | empty, see below |
| `storage_listen_port` | `OP_AGENT_STORAGE_LISTEN_PORT` | Its TCP port, 1 to 65535 | `8700` |
| `storage_hf_token_env` | `OP_AGENT_STORAGE_HF_TOKEN_ENV` | The **name** of the environment variable that holds the Hugging Face token (`[A-Za-z_][A-Za-z0-9_]*`); the token itself is never configured | unset |
| `storage_hf_endpoint` | `OP_AGENT_STORAGE_HF_ENDPOINT` | Hugging Face base URL: absolute `http(s)`, no credentials, query or fragment | `https://huggingface.co` |
| `storage_max_concurrent_transfers` | `OP_AGENT_STORAGE_MAX_CONCURRENT_TRANSFERS` | Hugging Face imports transferring at once, 1 to 16 | `2` |
| `storage_max_transfer_mbps` | `OP_AGENT_STORAGE_MAX_TRANSFER_MBPS` | Aggregate rate cap in Mbit/s, `0` = unlimited | `0` |

An explicit `0` for the port or the concurrency is a startup error.
`storage_max_transfer_mbps` is a cap on the transfers the storage server
**serves**, which are the copies of a later phase. It limits neither uploads nor
Hugging Face imports, and the agent only reports the value; there is no limiter
yet (R26).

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
  any queued or running job is `409 storage.package_busy`.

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
config's, and is sent only to an agent that declared `storage_role`.

**Feature negotiation.** The gateway declares `storage_transfers` (gateway-only);
the agent fetches and applies nothing while the gateway does not. The agent
declares `storage_role` (agent-only), and the gateway delivers and accepts nothing
for an agent that did not. The agent applies the **first** document it holds as
authoritative for its staging, so the driver never applies before a real document
(cache, a `200` or a valid push) is held, and the gateway never serves a document
it did not derive: an empty one would make the agent delete the staging of every
job.

**The document** is `{etag, storage?}`. `storage` is present only while the server
carries the `storage` role and holds four arrays:

| Array | Entry |
|---|---|
| `uploads` | `{job_id, secret_sha256, package, expected_sha256?}`: one browser upload the agent accepts; `expected_sha256` is an optional map from a file's `rel_path` to its expected SHA-256. Only the SHA-256 of the session secret travels, never the secret. |
| `hf_lists` | `{request_id, repo, revision}`: a repository to list |
| `hf_imports` | `{job_id, package, repo, commit, files[]}`: one import; each file `{path, rel_path, size, lfs_sha256?, blob_id?}` |
| `deletes` | `{job_id, package_id}`: a package to remove |

Entries come from the **running** jobs whose source is this server (a queued
import is not delivered until it starts) plus the pending list requests. A job
whose package snapshot cannot be read is failed (`job.snapshot_invalid`) instead of
blocking the others.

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
`PUT /v1/uploads/{job}/files/{index}?offset=N`. Every request carries the session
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

A job is a row of `storage_jobs`: `kind` is `upload`, `hf_import` or
`storage_delete` today, `state` is `queued`, `running`, `done`, `failed` or
`cancelled`. The row carries the **package snapshot** (the package as it was when
the job was created), so the document is derived from the job alone and the history
survives the package. `GET /api/portal/storage-servers/{id}/jobs?active=1&limit=N`
(manage gate; `limit` default 50, at most 500, a bad value `400
storage.invalid_limit`) lists the jobs of the server newest first, each with
`id`, `kind`, `state`, `initiated_by(_name)`, `source_server_id`,
`target_server_id`, `package_id`, `error_code`, `error_message`, `package` (the
snapshot), `bytes_total`, `created_at`, `started_at`, `finished_at` and, while
running, `progress`.

**Progress** is volatile: the gateway keeps the newest report of each running job
in a registry in memory (`phase`, `bytes_done`, `bytes_total`, `rate_bps`,
`eta_seconds` derived from the rate and null while the rate is zero,
`current_file`, `updated_at`, each bounded) and overlays it on the list. Only the
outcome is persisted. An entry is dropped when its job reaches a terminal report or
is cancelled, and pruned an hour after its last report.

**History is never pruned automatically.** The job rows, with their snapshots, are
the audit trail; the table has no foreign keys so it outlives packages and servers.

**Cancel.** `POST /api/portal/storage-jobs/{job}/cancel` (manage gate on the job's
server; `204`; `409 storage.job_finished` for a finished job) finishes a queued or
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
life is old: an agent-driven job (`hf_import`, `storage_delete`) 10 minutes after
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
A `missing` package is not copyable (a later phase) until it is deleted or its files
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
capability digest and access-policy port per server, and the mutex that serializes
catalog changes and the import queue (`catalogMu`). The gateway is deliberately
deployed with `replicas: 1` (the shipped Kubernetes manifest requires it, also
for the peer identity of its mesh sidecar); a second replica would drop a
listing result that lands on another process and break the import cap. High
availability would have to move this state into the store.

## 16. Planned and not built

The feature is intended to continue with copying packages between storage servers
and an install ledger for the install side of a server. None of this exists, and
this document makes no statement about its behaviour. The code reserves the job
kinds `copy` and `installed_delete` and the `target_server_id` column; nothing
creates or reads them yet.

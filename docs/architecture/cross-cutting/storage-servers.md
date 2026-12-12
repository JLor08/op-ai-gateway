# Storage Servers: Roles, Rights, Catalog, Transfers, Installed Packages and Disk Telemetry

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
install directory. The target records every install in its **install ledger**
([§17](#17-the-install-ledger)); with the agent-local opt-in
`runtime_allow_installed_binaries` an installed binary may run without an allowlist
entry, bound to the ledger's hashes of its whole package and re-verified before every
start ([§18](#18-installed-binaries-the-local-opt-in)), and the AI server's managers see
the installed packages and can delete them through the ledger
([§19](#19-installed-packages-and-their-deletion)). A binary package may also be an **install
package** ([§20](#20-install-packages-descriptor-scripts-and-snapshots)): an `op-package.json` descriptor names its platform, an optional `sh`
install script and the entry points that may start. Under a second agent-local opt-in,
`install_allow_scripts`, the target runs the script at the package's final path, seals the
resulting tree read-only and records a snapshot of it, natively on Linux and macOS or inside a
WSL distro of a Windows agent through a stateless helper (the Linux agent binary); the start
check runs off the runtime's event loop. A storage server with a mirror directory also serves
**package indexes, Hugging Face repositories, plain file downloads, apt archives and OCI
registries** to the AI servers as a pull-through cache, reached through a
local forwarder on each AI server: the [Storage Mirror](storage-mirror.md) chapter describes it
([§24](#24-storage-mirror)).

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
(storage copy reachability is a gateway-managed NetBird family with a 24 h linger) and
[ADR-137](../09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start)
(installed binaries run only under the agent-local opt-in, bound to the ledger hashes of
the whole package and re-verified before every start) and
[ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)
(install packages run an `sh` script at the final path under a local opt-in, are sealed and
snapshotted, and are verified off the event loop; WSL targets use the Linux agent binary as a
stateless helper) and
[ADR-140](../09-architecture-decisions.md#adr-140--the-storage-mirror-is-a-pull-through-cache-inside-the-storage-agent-reached-through-a-local-forwarder-with-per-ai-server-read-keys-source-types-are-agent-adapters-system-setup-is-a-one-time-manual-sudo-command)
(the storage mirror, [Storage Mirror](storage-mirror.md)).

## Intent, guarantees and the approaches taken

Before the feature every model file and every model-server binary was put onto each AI
server by hand; a runtime spec only referenced a path. Storage servers hold binaries and
models in one managed place, an operator fills them from the portal (upload, or a Hugging
Face download) and copies packages onto the AI servers they manage, the copy running
directly between the two agents with live progress in the portal.

The overriding requirement is that **nobody can put anything onto an AI server** except an
authorized operator, only a catalogued package, only into directories the AI server itself
allows, and protected against manipulation by checksums. The design therefore treats these
as failures even if everything else works:

- any path by which the gateway alone, without an agent-local opt-in on the AI server, can
  make a new binary executable there ([§18](#18-installed-binaries-the-local-opt-in)), or make an
  install script run there ([§20](#20-install-packages-descriptor-scripts-and-snapshots));
- an install script running as root, natively or in WSL;
- any write by the target agent outside its locally configured install directories, or at a
  path chosen by the gateway or the storage server ([§16.4](#164-the-target-pulls-verifies-and-installs));
- a file becoming visible at its final path before its hash was verified;
- model bytes flowing through the gateway on the copy path;
- a Hugging Face token stored in the gateway ([§11](#11-hugging-face-import)).

**Not in scope:** discovering files an operator placed into a storage directory by hand
(only uploaded or imported packages are catalogued), copying between AI servers or back to a
storage server, replicating packages between storage servers, the package mirror itself (a
chapter of its own, [Storage Mirror](storage-mirror.md); install scripts receive its
environment, [§20](#20-install-packages-descriptor-scripts-and-snapshots)), native Windows install scripts, updating or re-running a script in
place (a new version is a new package), sources other than Hugging Face, and wiring installed packages into runtime specs automatically: there is no
`${MODELS_DIR}` placeholder (the placeholder rules pass such a token through literally), the
portal shows the absolute installed path to paste instead ([§19](#19-installed-packages-and-their-deletion)).

| Question | Chosen | Rejected, and why |
|---|---|---|
| How a storage server exists | A **role** on the existing `ai_servers` row ([§1](#1-server-roles), [ADR-131](../09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule)): enrollment, NetBird peers and policies, certificates, resource groups and telemetry are reused, and one host can do both jobs | A separate `storage_servers` entity: every one of those would have been duplicated or generalized, and a host doing both jobs would need two enrollments |
| Transport of a copy | The **target pulls** from a listener on the storage agent ([ADR-135](../09-architecture-decisions.md#adr-135--the-copy-target-pulls-under-a-per-job-secret-bound-to-package-requester-and-expiry-verifies-against-the-gateway-catalog-stages-inside-the-install-dir-and-renames-atomically)): an AI server opens no new port and takes only what a gateway job asked for | Storage pushes (a listener on every AI server); a relay through the gateway (bandwidth, and the gateway is not on the data path); external object storage (upload, import and telemetry must live in the agent) |
| Multi-file packages | **Models as individual files, binaries as one archive** (`zip` or `tar.gz`) unpacked on the AI server ([§7](#7-the-storage-catalog)) | Packing 100+ GB of model files: too slow, and double disk space |
| Making a copied binary runnable | **A local opt-in on the AI server** bound to the ledger hashes ([§18](#18-installed-binaries-the-local-opt-in), [ADR-137](../09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start)) | Only a hand-edited allowlist (safe, but a copy is never enough on its own; it stays the behaviour with the opt-in off); the gateway marking binaries allowed (breaks [ADR-024](../09-architecture-decisions.md#adr-024--managed-runtime-the-gateway-specifies-the-launch-the-ai-server-permits-it)) |
| Python-environment engines (vLLM, SGLang) | **A descriptor and an `sh` install script inside the archive**, run at the final path under the local opt-in `install_allow_scripts`, the result sealed and snapshotted ([§20](#20-install-packages-descriptor-scripts-and-snapshots), [ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)); in WSL through the Linux agent binary as a stateless helper | Shell commands through `wsl.exe` (a second, drifting implementation of the archive and tree checks); a separate agent inside the distro (two servers sharing GPUs unknowingly); running the script in staging (a venv bakes its own path in) |
| How the gateway asks agents for work | **Desired-state entries** of a per-agent document, results reported upward ([§8](#8-the-transfer-document-and-reports), [ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)) | One-shot commands over the WebSocket: a lost frame loses the command |

The whole feature ships behind named feature flags ([Agent runtime §7](agent-runtime-manager.md#7-feature-negotiation)):
an older agent declares none of them and is delivered nothing, so it is byte-identical on the
wire and the portal hides what it cannot do. The security model as a whole is summarized in
[Security: storage servers, threats and defences](security-auth-rbac.md#storage-servers-threats-and-defences).

## 1. Server roles

`ai_servers.roles` ([migration 126](../reference/data-model.md#4-migration-history-135-migrations))
is a comma-joined list in canonical order, `text not null default 'ai'`. The
vocabulary is exactly `ai` and `storage`; a server carries at least one. Every
row that existed before the migration reads back as `ai` only, so an AI-only
installation behaves exactly as before.

| Writer | Effect |
|---|---|
| `CreateAIServer` (`POST /api/portal/servers`, optional `roles`) | Sets the roles at creation; absent means `ai`. |
| `UpdateServerRoles` (`PUT /api/portal/servers/{id}/roles`) | The only later writer. The full-row `UpdateAIServer` never writes `roles`, so an unrelated edit cannot change them. |

`PUT .../roles` takes `{"roles":[...]}` and answers the server DTO.
Removing a role that is still in use is refused with `409 server.role_in_use`:
`ai` while the server still has applications, `storage` while the server is the
source of a queued or running storage job (an upload, import or package delete, or
a copy it serves), because those jobs would drop out of its agent's transfer
document at once and fail only on their timeouts. An empty list is `400 server.roles_empty`, a name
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

The ServerAgent (0.28.0, features `disk_telemetry`, `storage_role`, `storage_target` and
`runtime_installed_binaries`; 0.29.0 adds `install_scripts` and `install_wsl_targets`,
[§20](#20-install-packages-descriptor-scripts-and-snapshots), [Agent runtime §7](agent-runtime-manager.md#7-feature-negotiation))
takes four optional absolute directories:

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
packages that copy jobs pull onto it ([§16](#16-copy-jobs)), recording each in its install
ledger ([§17](#17-the-install-ledger)). Every 0.28.0 agent declares `storage_target` and
`runtime_installed_binaries` (features are static); whether the role is configured travels in
the `install` block of its telemetry sample,
`{binaries_dir, models_dir, max_concurrent_transfers, allow_installed_binaries, platform?,
allow_scripts?, targets?}`, which the gateway validates (concurrency 1 to 16, else the block is
ignored; an unknown platform is cleared, and a malformed `targets` list, more than 9 rows, not
exactly one `native` row, a repeated target, a bad distro name, platform or helper status, is
dropped while the rest of the block is kept) and keeps in `server_transfer_capabilities.install_json`. `allow_installed_binaries` is the
**effective** opt-in of [§18](#18-installed-binaries-the-local-opt-in)
(`runtime_allow_installed_binaries` on **and** an install binaries directory configured); the
portal only shows it. A 0.29.0 agent adds the host's package `platform` (`linux-x86_64`,
`linux-aarch64`, `darwin-arm64` or `windows-x86_64`, absent on any other host), the effective
script opt-in `allow_scripts` (`install_allow_scripts` on, an install binaries directory
configured, the agent not running as uid 0, never on Windows) and `targets`: `{target:"native",
platform}` first, then one row per WSL install root ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). If either
role fails to start the agent logs it and carries on with its other roles.

**Storage and install directories must not overlap.** Both roles keep per-job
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
Face imports.

**The copy-target role has one more key**, on its runtime side:
`runtime_allow_installed_binaries` / `OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES` (bool, file
or environment only, no flag form, default `false`) lets an installed binary start without a
`runtime_allowed_binaries` entry, under the conditions of [§18](#18-installed-binaries-the-local-opt-in).
It takes effect only together with `install_binaries_dir`. The **install ledger path** is not
a setting: it is derived from `runtime_cache` ([§17](#17-the-install-ledger)).

**Install packages add four keys** (0.29.0, file or environment only, no flag form; any
violation is a startup error that names the setting), described in [§20](#20-install-packages-descriptor-scripts-and-snapshots):

| Config key | Env | Meaning | Default |
|---|---|---|---|
| `install_allow_scripts` | `OP_AGENT_INSTALL_ALLOW_SCRIPTS` | The opt-in for install scripts, natively and in WSL | `false` |
| `install_script_timeout` | `OP_AGENT_INSTALL_SCRIPT_TIMEOUT` | Upper bound of one script's run, `1m` to `24h` | `2h` |
| `install_wsl_roots` | `OP_AGENT_INSTALL_WSL_ROOTS` | Install roots inside WSL distros, `wsl://<distro>/<absolute clean path>` (not `/`), at most one per distro (compared case-insensitively) | none |
| `install_wsl_helpers` | `OP_AGENT_INSTALL_WSL_HELPERS` | The helper binary per root's distro, same form, exactly one per root and none without one | none |

A WSL root needs `runtime_wsl_exe`, a `runtime_wsl_user` other than root and `install_binaries_dir`
or `install_models_dir` (WSL copies stage natively).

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

- Directories on one volume are merged into one entry. A directory belongs to
  the partition with the longest mount point that contains it
  (`diskspace.LongestMountPoint`, also the volume key of the space
  reservations). On Windows the comparison ignores case, accepts either
  separator and takes a bare drive as gopsutil reports it (`C:`) as the drive
  root. Go's `filepath.Clean("C:")` is the drive-relative `C:.`, which
  contains no absolute path, so the match uses plain string rules
  (`LongestMountPointFor`) that are tested with Windows inputs on every host.
- The mount table is the whole table (`diskspace.Partitions`, gopsutil with
  `all = true`), not gopsutil's physical-only view. On Linux that view drops
  every `nodev` filesystem (overlay, tmpfs, NFS, CIFS, FUSE) and every bind
  mount. A container's overlay root and its volumes (binds) then went
  unresolved, and a directory on a tmpfs, network or bind mount on a host
  was attributed to the block-device mount beneath it, for telemetry and for
  the space reservations alike. Pseudo filesystems in the table (`/proc`,
  `/sys`) are harmless: no configured directory lies beneath them.
- I/O counters (read/write) belong only to a block device: a partition whose
  device is not under `/dev/` (or a drive on Windows) carries none, so an NFS
  or CIFS source such as `nas:/export/sda` never borrows the counters of a
  local disk with the same base name.
- A directory whose volume cannot be resolved is reported as
  `volume = "unresolved:<kind>"`, one entry per kind, without I/O counters (read/write). The
  portal shows it as unknown rather than guessing.
- A failing or hung directory is skipped: each call is bounded by the collect
  timeout, so one stalled mount cannot delay the sample.

Gateway ingest (`internal/gateway/agent_ingest.go`) sanitizes the list before it
is stored in `server_telemetry_samples.disks_json`
([migration 127](../reference/data-model.md#4-migration-history-135-migrations),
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
- An AI server's row action **Kopien und Installationen** ("Copies and installations") opens
  one sub-view with `InstalledPackagesSection` above the server-scope `StorageJobsSection` (the
  copy jobs onto the server, [§16.5](#165-outcomes-cancel-and-progress)). The installed
  packages ([§19](#19-installed-packages-and-their-deletion)) are listed with kind, category,
  name, version, size, install time and the **absolute installed path** with a copy button (to
  paste into a runtime spec), a delete action behind a confirmation that names the package and
  states that only files the agent installed are removed, and the state of a running or failed
  delete inline (`install.package_in_use` stays visible until the next delete). A warning banner
  says that installed binaries run only once `runtime_allow_installed_binaries` is enabled on
  the agent, shown while the agent supports installed packages but reports the opt-in off; an
  agent that does not declare `runtime_installed_binaries` and `storage_target` gets a note
  that it is too old instead. The view also shows the free space of the volumes holding the
  install directories (from the performance history). It polls once a second while a delete is
  active and until the deleted row leaves the next inventory (at most 120 polls).
- The **Kopieren** dialog labels `copy.already_present` ("bereits vorhanden") and
  `copy.collision` per target ([§16.1](#161-creating-copies)). It lists one row per AI server and
  copy target, a WSL target labelled `<server> · WSL <distro>`, shows the platform warning, the
  refusal reason and, for a stopped distro whose helper was ok at its last run, that the copy
  starts it, and posts `targets` ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).
- The catalog shows a binary's platform (or unknown), a script badge, the entry points and the
  `network` flag. The job lists label the `scripting` phase and a copy's WSL target and show a scripted copy's log to those who
  manage its target, in a collapsible block as plain text with terminal escape sequences
  stripped. The installed packages show their target and, when the witness says the state
  changed, a **State changed** marker whose tooltip names the verification class, since when it
  holds and whether the snapshot digest differs from the install's.
- The co-manager editor offers **Storage-Server verwalten**
  (`can_manage_storage_servers`).
- The resource-group provision editor has a **Storage-Zugriff** entry that reads
  and writes the storage provisions.

## 7. The storage catalog

The gateway holds the catalog; the agent keeps a manifest of what is on its disk.
Four tables carry it ([Data Model](../reference/data-model.md#storage-servers),
[migration 128](../reference/data-model.md#4-migration-history-135-migrations)):
`storage_packages`, `storage_package_files`, `storage_jobs` and
`server_transfer_capabilities`.

**A package** is a binary or a model on one storage server.

| | Binary | Model |
|---|---|---|
| Key (unique per server) | `(name, version)` | `(category, name)` |
| `category` | none | `chat`, `embedding`, `reranker`, `image`, `asr`, `tts` or `other` |
| `version` | required, a safe segment | **none**: a model has no version; a version is `400 storage.version_not_allowed` |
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
  (a binary's archive entries), the descriptor of an install package ([§20](#20-install-packages-descriptor-scripts-and-snapshots)):
  `platform` (`''` for a legacy package and a model), `install_script` (a boolean: whether
  the descriptor names one, never its path), `entrypoints` (always an array) and `network`,
  and `created_at`. The descriptor comes from the storage agent's ingest result; the gateway
  validates it again with its own copy of the rules and stores the re-marshalled document in
  `descriptor_json` with its `platform` (migration 130). A reported descriptor that fails that
  check fails the ingest closed with `archive.descriptor_invalid` (the package goes the way of a
  rejected ingest: `deleting`, then removed from the storage server); it is never stored as a
  legacy package, which would offer a script package as a plain archive past the script and
  platform gates (a newer storage agent's descriptor this gateway does not understand, for
  example).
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
config's, and is sent only to an agent that declared `storage_role`, `storage_target` or
`mirror_client` (the last one for the storage mirror's client section,
[Storage Mirror §11](storage-mirror.md#11-documents-reports-and-budgets)).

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

**Held documents.** The gateway answers `GET /api/agent/v1/transfers` with
`503` and `Retry-After: 1` instead of a document in two cases, and never pushes a
held document:

- `transfers.agent_features_pending`: the agent's feature declaration is not known yet
  (after a gateway start, until its first telemetry sample). Whether the document has a
  `target` section depends on `storage_target`, and an agent handed a document without
  one drops every copy and deletes its staging. When the declaration becomes known, or
  `storage_role`, `storage_target`, `mirror_serve` or `mirror_client` flips, the ingest pushes
  the document (the same place the runtime config is pushed); a flip of `mirror_serve` also
  publishes the documents of the AI servers that route to that server's mirror.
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
expires_at, target?}` per running copy onto this server: `package` is `{id, kind, category,
name, version, archive_format, files[]}` with the gateway manifest, `entries` and
`unpacked_bytes` (binary only) come from the job's snapshot, `source` is `{host, port,
tls, server_name?}` and `secret` is the plaintext copy secret (the target needs it to
authenticate; see the cache seal below). `target` is `wsl:<distro>` for a copy into a WSL install
root and absent for the agent's own host; a non-native target is only ever named to an agent
that declares `install_wsl_targets` ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). A copy past its pull (the last phase its target
reported to this gateway process is `installing` or `scripting`) keeps its entry when the network
path or the secret can no longer be derived or its source server is gone, with the last good
derivation or else without a source endpoint ([§16.3](#163-network-path-and-transport)); the
target ignores any source change, an invalid one included, for a job from `verifying` on. It also holds `deletes[]`, one `{job_id,
install_job_id}` per running `delete_installed` job of this server
([§19](#19-installed-packages-and-their-deletion)); both arrays are always present, possibly
empty.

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
current_file?, error_code?, error_message?, result?, script_log?}`; the phases are `queued`,
`transferring`, `verifying`, `extracting`, `installing`, `scripting` (an install script runs at
the final path, [§20](#20-install-packages-descriptor-scripts-and-snapshots)) and the terminal `done`, `failed`, `cancelled`. A `result` is
`{files[], entries?, unpacked_bytes?, descriptor?, path?, snapshot_digest?}`: `descriptor` is an
ingested binary's `op-package.json`, `snapshot_digest` the digest over a scripted copy's sealed
tree. `script_log` is the tail (at most 16 KiB of UTF-8) of a scripted install's output, the one
free-text field of a report, sent with every report while the script runs and with the outcome.
One report must fit one WebSocket frame (1 MiB): when it would not, the agent cuts every script
log to an equal share of the room left, keeping each log's end.
A terminal outcome is **repeated** every report until the job leaves the document,
so a lost frame or a gateway store error retries by itself.

The gateway (`RecordTransferReport`) accepts an entry only for a **running** job
that names this server as its reporting server; an unknown, finished or foreign job
is dropped, except the late-done case of [§12](#12-ingest-jobs-progress-and-history). A report beyond 1024 jobs or
64 list results is `400 agent.transfer_report_invalid` (a bad WebSocket frame is
skipped and the stream continues); a store failure is `500
agent.transfer_report_failed` (on the WebSocket it is logged and the stream goes on); success answers `{"accepted":true,"server_id":...}`.
Error codes and messages from an agent are clamped (128 and 512 bytes, on a rune
boundary) and a result is stored only up to 1 MiB. A copy's script log is stored only with its
outcome (live progress does not carry it), NUL bytes dropped, invalid UTF-8 replaced and
clamped to its last 16 KiB.

## 9. The storage listener

Bytes never travel in the document. The storage agent runs an HTTP **listener** for
uploads on `storage_listen:storage_listen_port`. It serves two routes:
`GET /v1/uploads/{job}` (status: `{files:[{rel_path, received_bytes, complete}],
state, error_code?}` with state `receiving`, `finalizing`, `done` or `failed`) and
`PUT /v1/uploads/{job}/files/{index}?offset=N`; it serves a third route,
`GET` and `HEAD /v1/copies/{job}/files/{index}`, to copy targets ([§16](#16-copy-jobs)), and with
`mirror_dir` set a fourth, `GET` and `HEAD /v1/mirror/{source}/{path...}`, to mirror clients
under a read or peer key ([Storage Mirror §3.1](storage-mirror.md#31-routes-and-authorization)).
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
([§16](#16-copy-jobs), [Networking & Mesh §13](networking-mesh.md#13-storage-copy-policies-op-gw-storage)),
mirror clients and peer storage servers through `op-gw-mirror-<id>`
([Networking & Mesh §14](networking-mesh.md#14-storage-mirror-policies-op-gw-mirror)).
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
package becomes `ready`: exactly the snapshot's files with their sizes, a
lowercase hex SHA-256 each, equal to the expected one where the snapshot has one.
A mismatch fails the job with `upload.result_mismatch`, but the agent has already
installed the files, so the package becomes `deleting` behind a new `storage_delete`
job and **the agent removes it**; the delete outcome removes the row, or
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

A job is a row of `storage_jobs`: `kind` is `upload`, `hf_import`, `storage_delete`,
`copy` or `delete_installed` ([§19](#19-installed-packages-and-their-deletion)), `state` is `queued`, `running`, `done`, `failed` or
`cancelled`. The row carries the **package snapshot** (the package as it was when
the job was created), so the document is derived from the job alone and the history
survives the package. `GET /api/portal/storage-servers/{id}/jobs?active=1&limit=N`
(manage gate; `limit` default 50, at most 500, a bad value `400
storage.invalid_limit`) lists the jobs of the server newest first, each with
`id`, `kind`, `state`, `initiated_by(_name)`, `source_server_id`,
`target_server_id`, `package_id`, `error_code`, `error_message`, `package` (the
snapshot), `bytes_total`, `created_at`, `started_at`, `finished_at` and, while
running, `progress`. A server's list holds only the jobs whose **source** it is (filtered in
the store, `StorageJobsBySource`, so `limit` counts listed jobs only): its uploads, imports and
package deletes, and the copies it serves. Jobs that only **target** the server are AI-side
operations of a dual-role server and are not in this storage-scope list: a copy onto it is
listed in the server-scope list behind the AI gate, reduced when the caller cannot see the
source ([§16.5](#165-outcomes-cancel-and-progress)), and a `delete_installed` job (it has no
source) is shown by the installed-package view. Listing them here would hand a storage-side
manager a hidden source's id, files, hashes and Hugging Face origin.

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
running job as `cancelled` and acts on the package: an `ingesting` package of
an upload or import becomes `failed` with `job.cancelled`, a `deleting` package
returns to the state its delete recorded (judged against the last inventory, or
`failed` for a rejected upload), a freed import slot starts the next queued import,
and the document is pushed, so the agent drops the job, removes its staging and
undoes a partial install.

**Late done reports.** If the agent finishes an upload or import **after** the
job was cancelled or failed by the sweeper (`job.agent_silent`, `upload.expired`),
its done report removes nothing by itself: the files are on disk but were never
verified or catalogued. The gateway creates one `storage_delete` job for it (its id
derived from the ingest job's id, so it is created once however often the agent
repeats the report, also across restarts) and marks the package `deleting` with
`job.cancelled_installed`; a failed delete restores `failed` with that code and the
name stays blocked until a delete through the agent succeeds. A cancel or sweep that
lands while a done outcome is being recorded takes the same path.

**The sweeper** runs every 30 s and fails a **running** job whose newest sign of
life is old: an agent-driven job (`hf_import`, `storage_delete`, `copy`, `delete_installed`) 10 minutes after
its start or last report (`job.agent_silent`), an `upload` 24 hours after its start
or its last relayed chunk (`upload.expired`; uploads are not judged by reports). The
silence is measured from **at least the gateway process start**, so a gateway
restart is never read as agent silence. The sweep also releases queued imports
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
the next one). **Orphan packages**, an `ingesting` or `deleting` package with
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
  refused.
- Refused ZIP shapes: `bsdtar` writing to stdout (zero padding after the end of
  central directory record), Info-ZIP `zip -fz -` (malformed offsets), and Stored
  entries with a data descriptor whose content contains the descriptor signature
  `PK\x07\x08`.
- A `tar.gz` may carry up to 1 MiB of zero padding after the end marker, nothing
  else.

**Executable bits.** An entry is executable in the listing when its Unix mode has the owner
execute bit: a `tar.gz` header's mode, a ZIP entry's mode only when the ZIP's "version made by"
names a Unix or macOS creator (Go's `archive/zip`). A ZIP made on Windows (7-Zip,
`Compress-Archive`, `tar.exe -a`: creator FAT, NTFS or VFAT) carries no Unix mode, so **none** of
its entries is executable in the listing, not even an `.exe`. The listing stays this
host-independent verdict, because the gateway stores it with the package and the extraction on
the target requires it bit for bit ([§16.4](#164-the-target-pulls-verifies-and-installs)). A
Windows host derives executability from the name when it records the install
([§17](#17-the-install-ledger)).

**The descriptor.** A root entry `op-package.json` (a file, not a directory) makes the archive an
**install package**, and the inspection parses it with the same walk (`pkgfmt.ParseDescriptor`
and `Descriptor.CheckAgainst`): at most 64 KiB, one JSON object with no unknown field and no
trailing data, `platform` one of `linux-x86_64`, `linux-aarch64`, `darwin-arm64` and
`windows-x86_64`, an optional `install_script` that must be a file of the archive and is refused
for `windows-x86_64`, `entrypoints` (1 to 16 with a script, 0 to 16 without), each path a clean
relative archive name without a backslash, and an informational `network` flag. Without a
script every entry point must be an executable file of the archive (for `windows-x86_64` a
`.exe` counts as executable); with one the entry points name files of the tree the script leaves,
which are checked after it ran. A violation refuses the archive with `archive.descriptor_invalid`,
at ingest and again at extraction on the target. An archive without the file is a **legacy**
package. The gateway keeps its own copy of these rules (`internal/portal/storage_descriptor.go`;
it cannot import the agent's module) and checks a reported descriptor again before it stores it,
refusing the ingest with the same code when it does not validate ([§7](#7-the-storage-catalog)). What the target does with
it is [§20](#20-install-packages-descriptor-scripts-and-snapshots).

## 15. Runtime state and the single gateway process

The storage state that is **not** in the store lives in the memory of the one
gateway process: the Hugging Face listing cache, the relayed-chunk times of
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
  `{"data":[{server_id, name, target, target_label, platform, platform_warning, eligible,
  reason?, fits?, free_bytes?, required_bytes?, distro_stopped?}]}`: one row per **copy
  target** of every AI server the caller manages (`authorizeServer`) except the source, with the
  verdict below. A server always has the row `native` (its own host); an agent that declares
  `install_wsl_targets` adds one row `wsl:<distro>` per WSL install root it reports
  ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). `target_label` is `native` or the distro, `platform` the target's package platform,
  `platform_warning` marks a package offered without a platform match (below), and
  `distro_stopped` a WSL target whose distro is stopped while its helper was ok when it last ran:
  a copy there starts the distro.
- `POST /api/portal/storage-servers/{id}/packages/{pkg}/copies` takes
  `{"targets":[{server_id, target}]}` (`target` `native`, also when empty, or `wsl:<distro>`), or
  the older `{"target_server_ids":[...]}`, which copies natively; both at once is `400
  storage.copy_invalid`. After a repeated target is collapsed into its first occurrence 1 to 32
  remain, each server id a safe segment and each target well formed, else `400
  storage.copy_invalid`; a duplicate is not an error. It answers `200 {"data":[{target_server_id,
  target, job?, error_code?}]}`, one result per target in request order: the queued job, or the
  code the target was refused with. Targets are independent: one refusal or store failure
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
result `error_code` of `copies` (`copyVerdict` and `copyPackageVerdict` in
`internal/portal/service_storage_copies.go`):

| Code | Meaning |
|---|---|
| `copy.target_not_configured` | The target's agent did not declare `storage_target`, or reported no install directory; also a WSL target the agent does not report, or one of an agent that does not declare `install_wsl_targets` |
| `copy.kind_not_configured` | It has no **native** install directory for the package's kind (`install_binaries` for a binary, `install_models` for a model); a WSL target needs it too, because a WSL copy stages natively |
| `copy.helper_unavailable` | A WSL target whose helper is not `ok`, unless the distro is `stopped` and its last check of the running distro was `ok` |
| `copy.scripts_unsupported` | A script package onto an agent that does not declare `install_scripts` (it would install the archive and never run the script) |
| `copy.platform_mismatch` | A binary whose descriptor platform is not the target's; a legacy binary (no descriptor) into a WSL target |
| `copy.scripts_not_allowed` | A script package onto a target whose effective script opt-in is off (the `install` block's `allow_scripts` natively, the row's `allow_scripts` in WSL) |
| `copy.already_present` | The target's installed inventory ([§19](#19-installed-packages-and-their-deletion)) holds, **on that target**, a package with the same kind, category, name and version **and** the same digest |
| `copy.collision` | It holds a package at the same coordinates on that target with a **different** digest; a copy never overwrites |
| `copy.already_running` | A queued or running copy of this package onto this server and target exists (a native copy and one into a distro of the same server are independent; also re-checked under the catalog lock at insert time) |
| `copy.no_network_path` | No allowed path ([§16.3](#163-network-path-and-transport)) |
| `copy.space_unknown` | A native target: no disk sample of the last 10 minutes names the install directory's kind |
| `copy.space_insufficient` | The free bytes are below `size + unpacked bytes + margin` (margin `max(1 GiB, bytes/50)` of that sum): natively the newest such sample's, in WSL the root's last reported `free_bytes` |

**Platform matching** applies to binaries only; a model goes to any platform. A legacy binary
goes natively only, offered with `platform_warning`. A script-less binary with a descriptor
whose platform differs from the target's is `copy.platform_mismatch`, except natively on a
target that reports no platform (an agent before 0.29.0, or a host that is none of the four
platforms): it is offered with `platform_warning` like a legacy package, and such an agent
installs it as a plain archive without enforcing the descriptor's entry-point limit. A script
package always needs an exact platform match. A WSL target without a reported `free_bytes` (no
ok `statfs` yet) skips the space verdict and is eligible without `fits`: the agent reserves the
space at admission and fails closed (`install.no_space`, `install.space_unknown`).

The two inventory verdicts apply only to a target whose agent declares
`runtime_installed_binaries` and `storage_target` (it reports the inventory); for any other
target the agent's own admission check is the guard (`install.target_exists`,
[§16.4](#164-the-target-pulls-verifies-and-installs)). The **digest** is the agent's
`pkgfmt.PackageDigest` and the gateway's `catalogPackageDigest`, the same function: hex
SHA-256 over `rel_path NUL sha256 LF` for every file of the package, sorted by `rel_path`
(ties by hash); for a binary the files are its one archive, for a model its files. Neither
refusal creates a job. An equal digest anywhere among the rows at those coordinates wins over a
collision.

**The job** is a queued `storage_jobs` row of kind `copy` with `source_server_id`,
`target_server_id`, `install_target` (`native` or `wsl:<distro>`), the initiating user, `bytes_total` = the package's archive or file
size, a fresh 32-byte secret sealed like an upload's and a **package snapshot**. The
snapshot is the package as it was then; a binary also carries its archive `entries`
listing and `unpacked_bytes`, and both agents' entries are built from the snapshot,
never from the live package row, so the package changing later cannot change a running
copy. A script package's snapshot is marked `install_script`, and every delivery checks that the
target agent still declares what the copy needs: a target that withdrew `install_scripts` (for a
script package) or `install_wsl_targets` (for a WSL target) fails the job permanently with
`copy.scripts_unsupported` or `copy.target_not_configured`. Creating the job first runs the storage policy pass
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
cap runs) only updates live progress and counts as a sign of life; it never changes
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
manifest's; otherwise the file is **re-hashed before serving**. That hash is memoized and
single-flight: the memo holds **one entry per served file**, keyed by `(storage root,
rel path)`, and the entry records the size and mtime it was computed for. A request at the same
size and mtime joins or reuses it, so several requests, or the retries of one target, share one
pass over the file; a request that sees another size or mtime cancels the stale entry and
starts a new one. The memo is therefore bounded by the number of package files. A running
rehash outlives its first requester, so a retry finds it; it is cancelled only when no grant
references it any more or the server closes. It is the only check that can take long, which is why the target treats its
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
TLS listener the entry carries the certificate domain as `server_name`. The target adopts a
changed path for a copy that is queued or already running: the entry's `source` (host, port,
`tls`, `server_name`) of the latest document replaces the one the job was admitted with, and the
pull reads it for every request attempt. A running job therefore continues from the new endpoint
at its next attempt (a dropped connection, the next file), resuming its staged bytes with a
`Range` request, instead of retrying the old endpoint until `copy.source_unreachable`. This
covers a listener that switches to TLS when its first leaf arrives, a new mesh or LAN address and
a changed `storage_listen_port`. Every target check below runs again on each new endpoint.

The **target refuses independently**: plaintext only to a mesh (`100.64.0.0/10`) or
loopback address (`copy.plaintext_refused`), however the gateway's document says, for the
admitted endpoint and for every later one. TLS is
verified against the agent's trust store (`trust.Store.ClientTLSConfig`: system roots plus
the gateway's CA bundle) with `ServerName` set to the entry's `server_name`; this check
ignores `tls_insecure`, so a storage copy always verifies the storage server's certificate
([Certificates & TLS §8](certificates-tls.md#8-ca-trusting-outbound-transport-server-agent)).
A verification failure is terminal, `copy.tls_verify_failed`. The client follows no
redirect (it would bypass the plaintext rule and forward the secret) and reads no proxy
from the environment. The storage listener's own transport rule is
[§9](#9-the-storage-listener).

**Derivation grace.** A derivation can fail on a reported value that may heal (no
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

**A copy past its pull no longer needs its source.** Once the target has reported `installing` or
`scripting` (the phase is remembered in memory per running copy), a failure that concerns only the
pull, no network path, an unopenable secret or a deleted source server, neither fails the job nor
holds the documents: the copy is delivered with its last good derivation or without a source
endpoint, is exempt from the grace, and the sweeper skips its source. Failing it would cancel a
running install script ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).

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
   overwritten, whatever it holds), with one exception: when the ledger holds a **committed
   record of this very job** at exactly that final path and kind, the job is already installed
   (a done report was lost, or the install was reconciled at start, [§17](#17-the-install-ledger))
   and it reports `done` with the record's files instead. The volume must hold the missing
   bytes plus the unpacked size, for a binary the **larger** of the document's
   `unpacked_bytes` and the sum of the entry listing's file sizes (a document understating
   the unpacked size cannot undercut the reservation): the agent reserves the **padded**
   need (`diskspace.SafetyMargin`) per job before writing and fails closed (`install.no_space`, or `install.space_unknown` when
   the free space cannot be read). A refused job is reported `failed` and its staging
   removed. At most `storage_max_concurrent_transfers` admitted jobs run; the rest report
   `queued`. A copy without a secret (the sealed cache could not be opened,
   [§8](#8-the-transfer-document-and-reports)) is not runnable and waits for the document
   that carries it.
2. **Pull.** Each manifest file is pulled in order, **resumably**, into
   `.staging/<job>/files/<index>` (a model, index-named like uploads) or
   `.staging/<job>/archive.<zip|tar.gz>` (a binary), through an append-only file whose
   SHA-256 state is checkpointed every 64 MiB and at the end of each request
   (`internal/resumable`). A restart continues from the checkpoint with a `Range` request; a
   file already staged to its full size goes straight to verification. The bearer is the
   job's secret. Timeouts: dial 10 s, TLS handshake 10 s, response header 30 s, a body that
   stops flowing 60 s.
3. **Verify.** Each file's SHA-256 is compared with the **gateway manifest** in the
   document, never with a value the storage agent reports (`copy.hash_mismatch`, the staged
   file is discarded; `copy.size_mismatch` for more or fewer bytes than the manifest). The
   digest is the hash state carried along while the bytes were written (checkpointed and
   restored on resume); the staged file is not read again for it. A binary's files are hashed
   again by the extraction (step 4); a model's verified files are renamed into place without
   another read, so bytes changed inside `.staging` after they were written (bit rot, or a
   local account writing into the install directory) would be installed and recorded under the
   manifest hashes. `.staging` lies inside the install directory, so this is the same trust
   boundary as the installed-binary verification: the install directories must be writable only
   by the agent's account ([§18](#18-installed-binaries-the-local-opt-in)).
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
5. **Rename and record.** Under one install lock the agent re-checks that the final path is
   absent, writes the ledger record as **pending** (`Begin`, persisted before anything moves; a
   failure is `install.record_failed` with nothing touched), creates the parent and renames the
   tree onto it, then **commits** the record (`Commit`). A package therefore becomes visible at
   its final path only after **every** file matched the manifest, in one step, and is
   recorded before it is visible. The report is then `done` with `result {path, files}`. A
   cancel that arrives during the rename, or a failed commit, moves the tree back into staging
   and drops the pending record (a failed commit reports `install.record_failed`); if the move
   back fails (a Windows open handle) and something remains at the final path, the pending
   record is **kept** for the reconcile at the next start ([§17](#17-the-install-ledger)).

**Install packages change the flow after step 4** ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). The target reads the descriptor
from its own extracted tree. A **scripted** package is checked first (`install.scripts_not_allowed`,
`install.platform_mismatch`, `install.script_root_refused`, `install.ledger_unavailable`, all
before anything moves), then step 5 writes the pending record in phase `scripting` and renames,
and the script runs at the final path (phase `scripting`); the tree is sealed and snapshotted and
the record committed only after it succeeded, and the `done` result carries the
`snapshot_digest`. Any failure removes the tree from the final path and drops the record. A
script-less package with a descriptor follows the steps above unchanged; its record keeps the
descriptor, which limits what may start to its declared entry points (none, when it declares
none). A copy into a **WSL** target pulls and verifies exactly
as above, natively, then streams into the distro through the helper ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).

Phases reported upward: `queued`, `transferring`, `verifying`, `extracting` (binary),
`installing`, `scripting` (a scripted package), then `done`, `failed` or `cancelled`. Retries: a connection error, a `5xx`, a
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
resume from their staged bytes. A copy that fails **at the target** or is cancelled before its
rename leaves nothing outside `.staging`. The one outcome that leaves installed files is a copy
the target finished (`done`) whose report the **gateway** then rejects (`copy.result_invalid`,
[§16.5](#165-outcomes-cancel-and-progress)): the target has renamed and recorded the package, so
it is listed among the installed packages and is removed with an installed-package delete
([§19](#19-installed-packages-and-their-deletion)). An agent that crashes after the rename but
before it reported is recognized by its ledger: the pending record is reconciled at start, and
the job, still in the document, reports `done` instead of `install.target_exists`. A **scripted**
copy is the exception to "nothing outside `.staging`": once renamed, a failure or cancel removes its
tree from the final path; an agent that stops cleanly mid-script removes the tree too, keeps the
staged archive and runs the job again after its restart; an agent that crashes mid-script leaves
the pending `scripting` record, whose tree the reconcile at start removes, and the job fails
`install.script_interrupted` instead of running again ([§17](#17-the-install-ledger)).

### 16.5 Outcomes, cancel and progress

**Outcome.** The gateway accepts a copy report only from the job's **target**
(`StorageJobReportedBy`). A `done` outcome is checked against the snapshot before it is
recorded (defence in depth, nothing else in a report is trusted): a non-empty installed
path of at most 4096 bytes, and the installed files. A model installs exactly the
snapshot's files (path, size, SHA-256); a binary installs the files its archive manifest
lists, compared by path and size and by SHA-256 where the manifest has one. A mismatch fails
the job with `copy.result_invalid`. The files stay on the target, but the target recorded them
in its ledger, so they appear in its installed packages and an AI-server manager deletes them
there ([§19](#19-installed-packages-and-their-deletion)). The stored result is `{path, files, snapshot_digest}`
only, whatever the agent sent; a `snapshot_digest` must be 64 lowercase hex digits and is also
written to the job's `snapshot_digest` column, the install side of the witness
([§20](#20-install-packages-descriptor-scripts-and-snapshots)). A failure outcome keeps the agent's code (clamped, [§8](#8-the-transfer-document-and-reports)).
The script log of a scripted copy is stored with every outcome, a failure and a rejected `done`
included, and shown (`script_log` on the job) only to a caller who manages the copy's
**target** server (`authorizeServer`): it is free text from that server. Every copy job carries
its `install_target`.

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
server sees the copies onto it) lists the copy jobs **onto** a server; the source storage
server's own storage-scope list ([§12](#12-ingest-jobs-progress-and-history)) holds the copies
it serves. A copy therefore appears once on each side: in the source's storage job list and in
the target's **Kopien und Installationen** view, never in the target's storage-scope list, even
when the target also carries the `storage` role. The portal's **Kopieren** dialog
(`CopyPackageDialog`, opened from the catalog of a ready package) lists the targets with their
verdicts and queues the copies; the target server's job section shows them with live progress,
and a copy job is a "Kopier-Job" in both lists.

**Server-scope job reduction.** A caller who manages the target but cannot see the
source's catalog gets a reduced job in the server-scope list: `id`, `kind`, `state`,
`progress`, `error_code` (not the free-text message, which may name an address or path),
timestamps, `initiated_by`, the target id, `bytes_total` and the package's
`kind`, `category`, `name` and `version` are kept; `source_server_id` and `package_id` are
blank and the
snapshot's files, hashes, Hugging Face origin and archive manifest are dropped, because they
are storage-side data. A caller who can see the source gets the full job. The current file
name in the live progress is kept (it lands in the target's own install directory).

### 16.6 The NetBird path

Under deny-by-default a copy over the mesh needs a rule from the target to the storage
listener's port. The gateway manages it as its own policy family, `op-gw-storage-<storage
server id>`, for the copies on the mesh path that are queued, running, or **started** and
finished less than `StorageCopyPolicyLinger` = 24 h ago: consecutive copies then do not
each wait for a reconcile. A copy cancelled while still queued never used the path and does
not linger. The pass runs synchronously when copies are created (before they are released, so
the rule exists before the target first connects), in the fleet pass, and in the background
when a storage server's capability digest changes (the listener coming up, a port or TLS
change). While a copy's fresh derivation fails, its last good mesh derivation stands in
for up to the 5-minute grace, so a blip does not delete the rule under a running copy. The
family never touches `op-gw-access-` or `op-gw-rpc-` policies, nor they its policies; see
[Networking & Mesh §13](networking-mesh.md#13-storage-copy-policies-op-gw-storage) and
[ADR-136](../09-architecture-decisions.md#adr-136--storage-copy-reachability-is-a-gateway-managed-netbird-family-with-a-24-h-linger).
On a LAN path the operator's firewall must allow the port.

## 17. The install ledger

The copy target records every package it installs in an **install ledger**
(`server-agent/internal/install/ledger.go`), the agent's own record of what it put onto the
host with the SHA-256 of every file. Everything later builds on it: the installed-binary
opt-in ([§18](#18-installed-binaries-the-local-opt-in)), the installed inventory and deletion
([§19](#19-installed-packages-and-their-deletion)), and the recognition of a crashed install.

**Where it lives.** `Config.InstallLedgerPath()` is
`<directory of runtime_cache>/server-agent-install-ledger.json`, beside the runtime cache in
the agent's own state directory; it is not a setting. The agent opens it only when an install
directory is configured. Because a file dropped into an install or storage directory could
otherwise forge it, `config.Validate` refuses a layout in which the ledger path lies **inside**
`install_binaries_dir`, `install_models_dir`, `storage_binaries_dir` or `storage_models_dir`
(compared after cleaning, case-insensitively on Windows and macOS), and a relative ledger
path while an install directory is configured; the startup error names the setting, never a
path.

**The file.** `{"version":1,"records":[…],"pending":[…]}`. A record carries the copy job id,
the catalog package id, kind, category, name, version, the package **digest**
(`pkgfmt.PackageDigest` over the gateway manifest, [§16.1](#161-creating-copies)), the absolute
final path, the installed files (relative path, size, SHA-256, executable flag; a binary's files
are its archive's file entries, a model's its manifest files) and the install time. An install
package ([§20](#20-install-packages-descriptor-scripts-and-snapshots)) adds four fields: `Target` (`wsl:<distro>` for a package in a WSL distro, with
the distro spelled as configured and the path a Linux path there; absent natively), `Descriptor`
(the package's `op-package.json`, whose entry points are then the only files that may start),
`Phase` (on a pending record only: `scripting` while the tree is at its final path and the
script runs or ran there) and `SnapshotDigest` (a scripted install's digest over its sealed
tree). The ledger writes `"version":1` while no record (dormant ones included) uses one of them
and `"version":2` otherwise, so an agent downgraded below 0.29.0 keeps reading a ledger that holds
no install package; it reads both. A binary's
file is executable when its listing entry is ([§14](#14-archive-compatibility)) and, **on a
Windows host**, also when its name ends in `.exe` (ASCII case-insensitive,
`pkgfmt.HasExeSuffix`, the same rule `Permit` applies there, [§18](#18-installed-binaries-the-local-opt-in)):
Windows runs a file by its name, not by a mode bit, and a ZIP made on Windows carries no mode at
all. Libraries and DLLs need no flag; they are verified as listed files of the package. Elsewhere
the listing alone decides, so a Linux or macOS host never marks a file it extracted `0644`.
The rule applies when the record is written: a Windows install recorded before it marks no
`.exe` of a Windows-made ZIP executable and needs a delete and a new copy. It is
written with mode `0600` through an atomic replace: a dot-prefixed temporary file in the same
directory, `fsync`, `chmod 0600`, rename, and a directory `fsync` outside Windows; stale
temporary files are removed at open. A write that fails rolls the in-memory change back, so
memory never runs ahead of the file. Every record (written or loaded) is validated: a job id,
an absolute and clean path of exactly the shape the agent computes (`<install_binaries_dir>/<name>/<version>`
or `<install_models_dir>/<category>/<name>`, and the same under the configured WSL root of its
distro for a WSL record), at least one file,
each relative path local, clean and unique, a lowercase hex SHA-256, a size of at least 0, the
executable flag on binaries only; a second record with the same job id or path is a conflict.

**A corrupt ledger permits nothing and is never repaired from the disk.** A missing file is an
empty ledger. An unparsable file (malformed JSON, unknown fields, another version or trailing
data) makes the ledger **empty**, logged once, and is renamed aside at load. An unreadable file
(a read error other than "does not exist") also makes it empty and is logged once; it is
renamed aside just before the next write, so a transient read error never loses the file. The
aside name is `<path>.corrupt-<unixnano>-<random>`, created exclusively first, so an earlier
aside is never replaced; the agent never rebuilds
records from what lies in the install directories, because that would turn any file there into
a record. Nothing is then permitted or deletable through the ledger until new installs write a
fresh one. A single loaded record that fails validation (for example a forged path outside the
install directory) is kept dormant: it is written back unchanged and permits nothing.

**Snapshots live beside the ledger, not in it.** A scripted install's snapshot (every entry of
its sealed tree: path, type, mode, size and SHA-256, or the link target) is stored as
`<ledger dir>/server-agent-install-snapshots/<job id>.json` (mode `0600`, directory `0700`,
atomic replace), because the ledger is rewritten whole on every change and a snapshot may hold up
to 200,000 entries. It is read strictly, and its recomputed digest must equal the record's
`SnapshotDigest`; a missing, unreadable or different snapshot makes the record **dormant**
(it permits nothing and is not deletable through the ledger, as a record that fails validation).
Snapshots of records that no longer exist are removed.

**Two phases (Begin, Commit) and the reconcile at start.** The installer writes the record as
**pending** before the rename (`Begin`) and commits it after (`Commit`); a rollback drops it
(`Abort`). A pending record never permits a start, is never listed in the inventory and never
deletable. At open the ledger **reconciles** each pending record: when the final path is a real
directory, its tree passes the tree check of [§18](#18-installed-binaries-the-local-opt-in) (no
unlisted file, no link) and every listed file is a regular file with the recorded size and
SHA-256 (hashed afresh, no cache), and no committed record conflicts, the record is committed;
otherwise it is dropped and **the disk is not touched**. A rename is atomic, so a verified tree
at the recorded path is the install's own. The installer then answers the job, which is still
in the document, with `done` and the record's files instead of `install.target_exists`; the same
holds for any committed record of the job at its final path, so a done report lost before a
restart is not turned into a failure either.

**A pending `scripting` record is removed, not completed.** Its snapshot was never taken, so the
install cannot be finished: the reconcile removes the tree at the recorded final path and drops
the record, and the job reports `install.script_interrupted` and is not run again. This is the one
case where the reconcile touches the disk, and it is bounded: the path must still have the shape
the agent computes, must neither equal nor nest with the path of any other record, and every
directory from the install directory down to its parent must be a real directory; a link at the
final path is removed as a link, a directory is unsealed and removed with everything below it. A
failed check or removal keeps the record pending for the next start; a final path that does not
exist drops it. While a pending `scripting` record overlaps another record it stays pending until
that one is aborted or removed. WSL pending records are not settled at open: they wait for the
first call into their distro that may start it ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).

**Consumers.** The committed set, and every deleting mark set or cleared
([§19](#19-installed-packages-and-their-deletion)), signals changes per subscriber (one
latest-wins channel each):
the installed inventory ([§19](#19-installed-packages-and-their-deletion)), the binary
inventory and the hash prewarm ([§18](#18-installed-binaries-the-local-opt-in)); a changed
verification state of a snapshot package signals them too. The ledger lock
is a leaf: hashing and file system calls run outside it, and it calls nothing out.

## 18. Installed binaries: the local opt-in

An installed binary may run without a `runtime_allowed_binaries` entry only under the
agent-local opt-in `runtime_allow_installed_binaries`
([ADR-137](../09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start),
[Agent runtime §3.1.4](agent-runtime-manager.md#314-runtime_allow_installed_binaries-installed-binaries-under-the-local-opt-in)).
[ADR-024](../09-architecture-decisions.md#adr-024--managed-runtime-the-gateway-specifies-the-launch-the-ai-server-permits-it)
stays intact: the setting comes from the agent's file or environment only, nothing the gateway
sends can turn it on or change the ledger, and with it off `LocalPolicy.Permit` behaves exactly
as before, including refusing everything on an empty allowlist.

**What permits a start.** The local policy gets the ledger as its verifier only when the opt-in
is on, `install_binaries_dir` is set and the ledger opened. A native spec's binary that is not
an exact allowlist entry is then permitted when **all** of this holds:

1. **The path is the recorded one, spelled canonically.** `spec.binary` is absolute and already
   clean (no `..` element, no trailing separator), lies under the install binaries directory and
   names an **entry point** of a record: for a package with a descriptor its declared entry
   points (in a snapshot package those the snapshot holds as executable regular files), for a
   legacy package every file the ledger marks executable ([§20](#20-install-packages-descriptor-scripts-and-snapshots)), compared exactly on Unix and with **ASCII-only**
   case folding on Windows and macOS (never Unicode folding). The path `Lstat`s to a regular file
   (no symlink) that is the same file (`os.SameFile`) as the recorded one, and every directory
   component below the install directory is a real directory and the same directory as the
   recorded one; the configured install directory itself may be a symlink (it is
   operator-trusted, like `runtime_allowed_dirs`). A hard-link or case alias of a package
   therefore does not verify. The runtime executes exactly this verified path (no `PATH` lookup,
   no symlink resolution); on Windows the binary must end in `.exe` (case-insensitive), so Go's
   extension search cannot substitute another file and `.bat`, `.cmd` and `.com` are refused.
   On Windows the ledger marks every `.exe` of a binary package executable, whatever mode bits
   the archive carried ([§17](#17-the-install-ledger)), so the `llama-server.exe` of a
   Windows-made release ZIP qualifies.
2. **The package is not being deleted** ([§19](#19-installed-packages-and-their-deletion)).
3. **The whole package is unchanged.** Every directory from the install directory down to the
   package is a real directory; the package tree is walked without following links, and a
   symlink, a special file or a **file not listed** by the record refuses (an unlisted real
   directory is allowed, since a directory carries no code; a file inside it is still
   unlisted). On-disk names are compared **byte-exactly** with the recorded ones. Every listed
   file, the binary and each shared library or DLL beside it, must be a regular file of the
   recorded size whose SHA-256 equals the record's. A **snapshot package** is checked against its
   snapshot instead ([§20](#20-install-packages-descriptor-scripts-and-snapshots)): every recorded entry must be there with its type and permission
   bits, a file with its size and SHA-256 and a symlink with its link target, and nothing else may
   be (an unlisted directory included).

A failure is `not_permitted` with `runtime: installed binary failed verification
(runtime_allow_installed_binaries): <class>`, the class being `file missing`, `file changed`,
`unexpected file`, `link changed` (a snapshot's symlink is gone, no longer a link or points
elsewhere), or `verification error` for anything else; the message never carries a path.
A binary that is not recorded at all gets the ordinary `is not in the allowed-binaries list`
refusal.

**Hashing, and where it runs.** A file's hash is cached by its identity, size and mtime, and on
Linux and macOS also its inode change time, for the ledger's files only (the cache is pruned on
every ledger change). The change time closes the cache against an in-place rewrite whose mtime
was set back: userland can set the mtime, never the ctime. On Windows the change time is
settable, so the key stays identity, size and mtime there. A **prewarm** goroutine keeps it
hot for binary packages (models are never hashed by the ledger), woken at start, after every
ledger change and every 10 minutes; the same goroutine re-verifies snapshot packages
([§20](#20-install-packages-descriptor-scripts-and-snapshots)), which have a cache of their own.

**No package walk on the event loop.** `Permit` runs on the runtime manager's event loop and
asks the ledger only `CheckInstalledEntrypoint` (`internal/runtime/policy_local.go`): the
deleting mark, then one `Lstat` of the entry point compared with the file the last off-loop check
saw, then that check's age. It permits only on a result whose check **ended** at most 30 s ago
(and not more than 30 s in the future); a check longer than 30 s still lets its start go. Anything
else is "cold" (or "entry point changed"), which is no refusal: the instance waits in a
**verifying** state before admission, queued, nothing evicted, while a goroutine
(`requestInstalledVerify`, one per binary however many instances wait) runs the warm check (a
stat walk of the package that takes hashes from the cache and answers cold for any file the
cache does not cover) and, when that finds the cache cold, the full verification. A failure
refuses every waiting instance with the class; a success wakes admission, which asks `Permit`
again in the turn that starts the process, so a delete that marked the package meanwhile is still
refused. If the entry point changed again right after a successful check, one more check runs,
and a second change in a row refuses the start as `file changed`. A burst instance does not wait:
it is refused with no capacity while the check runs, so the gateway's next attempt finds it warm.
The cost bound on the loop is therefore one `Lstat` per start; the warm check costs a `stat` per
package entry (up to 200,000 for a snapshot package) and the full check one package's bytes, both
off the loop, and request routing never waits for them ([Agent runtime
§3.1.4](agent-runtime-manager.md#314-runtime_allow_installed_binaries-installed-binaries-under-the-local-opt-in)).
A change elsewhere in the tree within the 30 s window is caught by the next start's check and by
the background re-verification, not by this start. The waiting instance's admission timeout keeps
running, so a request that triggers a slow first full verification of a large cold package can
time out; the next one finds the cache warm.

**What verification does not defend against: other writers of the install directory.** The
check before every start sees the disk as it is at that moment. A local account that can write
into the install binaries directory could replace a verified file after the check and before the
exec, or a library before the process loads it; on Windows an oplock makes that window
dependable. The install directories (`install_binaries_dir` and `install_models_dir`, `.staging`
included) must therefore be **writable only by the agent's account and administrators**; that is
an operator duty and an accepted residual, not something the agent can verify away. On Unix the
agent creates a missing install directory with mode `0700` and extracts files `0644`/`0755`, and
at start it logs a warning for each install directory that is group- or world-writable; the
warning names the setting (`install_binaries_dir`, `install_models_dir`), never the path. On
Windows the agent reads and sets no ACLs: a directory it creates inherits its parent's, and one
directly under a volume root commonly grants Authenticated Users the right to modify, so the
operator must restrict it.

**Work directory.** An installed binary is treated like an allowlisted one: an empty `work_dir`
runs it in its own (verified) package directory, `runtime_allowed_dirs` bounds a set one, and
`runtime_allow_binary_dirs` adds the verified binary's parent directory to the allowed set
([Agent runtime §3.1](agent-runtime-manager.md#31-the-agent-local-policy)).

**Binary inventory.** With the opt-in on, the telemetry's `binaries` list is the allowlist plus
the ledger's entry points under the install binaries directory (declared entry points, or every
executable file of a legacy package), and the entry points of WSL packages as
`wsl://<distro><path>` ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). An installed entry is
verified right before it is probed (`--version`, the RPC protocol banner) and probed at the very
path; one that fails verification is listed with `allowed: false`, no version, and is never
executed. The inventory rescans when the ledger changes. Version and RPC-protocol pairing then
work for installed binaries as for allowlisted ones; a runtime spec references the installed path
the portal shows ([§19](#19-installed-packages-and-their-deletion)).

## 19. Installed packages and their deletion

**The inventory.** The agent reports its committed ledger records as the telemetry sample's
`installed_packages`, a delta like `binaries`: absent means unchanged, `[]` means none, and the
list is sent on the first sample after start, after every ledger change (compared by hash), and
again on every reconnect and on the system-report cadence. An entry is `{job_id, package_id,
kind, category?, name, version?, digest, path, files, bytes, installed_at, target,
snapshot_digest?, verification?}`, `files` being the count and `bytes` the sum of the sizes;
`target` is `native` or `wsl:<distro>` (a WSL package's `path` is a Linux path inside the
distro), and a snapshot package carries the witness of [§20](#20-install-packages-descriptor-scripts-and-snapshots): the digest recomputed from its
tree once it was checked, and `verification` `{state, class?, at}`. Pending records are never listed; a record that is being
deleted still is. The gateway (`agent_ingest_installed.go`) ignores a delta of more than 4096
entries whole and drops a malformed entry (a job id or name that is not a safe segment, an
invalid category or kind, a digest or a non-empty `snapshot_digest` that is not 64 lowercase hex
digits, a target that is neither `native` nor `wsl:<distro>`, a malformed `verification` (an
unknown state, a class outside the allowlist, a class with `ok`, no time), a path that is not
absolute for its target (natively POSIX, a drive letter or UNC; in a distro POSIX only) or longer
than 4096 bytes, a repeated job id; a missing target is native); it clamps negative counts to 0 and
replaces the server's rows in `server_installed_packages`
([migration 129](../reference/data-model.md#4-migration-history-135-migrations)) wholesale. The
list is driven by the agent's ledger, never by jobs: a package whose copy job ended `cancelled`
or was swept while the target still finished it is listed and deletable like any other. A
finished delete does not edit the rows; the next sample drops the package.

**Routes** (both behind `authorizeServer`, [Security](security-auth-rbac.md#12-delegated--resource-scoped-authorization)):

- `GET /api/portal/servers/{id}/installed-packages` answers `{supported,
  allow_installed_binaries, packages}`. `supported` is whether the agent declares
  `runtime_installed_binaries` **and** `storage_target` (an agent whose declaration is not known
  yet counts as not supporting), `allow_installed_binaries` the effective opt-in from the
  `install` block ([§4](#4-agent-directories)). Each package is `{install_job_id, package_id,
  kind, category, name, version, digest, path, files, bytes, installed_at, delete_job?, target,
  snapshot_digest, install_snapshot_digest, state_changed, verification?}` (the last four are the
  display-only witness of [§20](#20-install-packages-descriptor-scripts-and-snapshots));
  `delete_job` is the running delete of the package, or else the newest delete of it that failed
  or was cancelled, until a delete succeeds.
- `DELETE /api/portal/servers/{id}/installed-packages/{installJobId}` answers `202` with the
  delete job. An agent that is not `supported` is `409 storage.installed_packages_unsupported`;
  an install job id the inventory does not list is `404 storage.installed_package_not_found`; a
  delete already running for the package answers that job.

**The job** is a `storage_jobs` row of kind `delete_installed`, created **running** (it counts
against no transfer cap, needs no network path and is never queued) with no source server, the
AI server as target, no catalog package id and a snapshot of the package's kind, category, name,
version and install job id. It reaches the agent as a `{job_id, install_job_id}` entry of the
document's `target.deletes` ([§8](#8-the-transfer-document-and-reports)), so only an agent that
declared `storage_target` is handed it; its outcome is accepted from the target alone. The
sweeper fails it like any agent job (`job.agent_silent`, `job.server_deleted` for a deleted
target; the empty source is ignored), and a cancel is admitted for whoever passes
`authorizeServer` on the target.

**What the agent removes.** The delete runs outside the copy concurrency cap and reports `queued`
until its outcome:

1. No ledger at all: `install.ledger_unavailable`. No committed record for the install job id:
   `done` (idempotent, also after a restart with the entry still in the document).
2. Under the install lock the record is **marked deleting** (in memory): from then on the ledger
   answers "not installed" for its files, so a start of the package is refused (and a
   binary-inventory scan in that window lists the binary as not allowed). Only then is the runtime asked which binaries its live
   instances run (`BinariesInUse`, every native instance with a process or in a starting,
   running, draining, backoff or VRAM-pending state). `Permit` and the exec of a start run in one
   turn of the runtime's event loop and the question is answered on that loop, so a start either
   happened before the answer (it is in the list) or comes after the mark (it is refused). A
   match, by the ledger's own path key or by `os.SameFile`, clears the mark and fails the job with
   `install.package_in_use`; nothing is touched.
3. Otherwise the agent recomputes the package path from the record's validated segments and
   requires it to equal the recorded path exactly (a mismatch is `copy.invalid_job`). Through the
   install directory's `os.Root`, every component of the package path must be present under its
   **byte-exact** recorded name as a real directory, never a link. The package directory is then
   opened as its own `os.Root`, and the opened directory must be the very one the checks saw
   (`os.SameFile` against the checked `Lstat` of the last component): `os.Root` resolves the
   path again and follows a link that stays inside the install directory, so a directory swapped
   onto the package path in between is refused with `copy.io_failed`, nothing removed and the
   record kept. Inside it, every intermediate directory and every file must be present under its
   byte-exact recorded name, as a real directory or a regular file, and never a link; anything
   else is "not ours" and skipped. Each
   such file is removed, then **empty** directories are removed bottom-up inside the package and
   finally the package directory if it is empty; nothing above it is touched (a binary's
   `<name>/` stays). A foreign file, a differently cased file that replaced a recorded one, and
   every directory holding them survive. A read, `Lstat` or remove error fails the job
   `copy.io_failed`, clears the mark and **keeps the record**, so the delete can run again.
4. The ledger record is removed **last** (which clears the mark); a failure there is
   `install.record_failed` with the files gone, and a re-run is idempotent. Then `done`.

Setting and clearing the mark wake the binary inventory, so after a refused delete it lists the
package's binaries as verified again at once rather than at its next periodic scan.

**Models in use are not detected.** The in-use question covers binaries only. A runtime spec
names its model files only inside free-form `args` (or `env`, or config file content), never in a
structured field, so the agent cannot tell which installed model a live instance loaded, and it
does not guess by parsing arguments. Deleting a model package that a running instance uses is
therefore not refused: on Linux and macOS the files are unlinked, the instance keeps its open
files and fails to load the model at its next start; on Windows a file held open fails its
removal, the job fails `copy.io_failed` with the other files already gone and the record kept, and
the delete can be repeated once the instance is stopped. Stop the instances that use a model
before deleting it.

A copy into the same final path and a delete are serialized by the install lock: the copy
either sees the path and fails `install.target_exists`, or runs after the delete finished.

**A snapshot package is removed by its snapshot.** Its tree is sealed and may hold links and
directories the archive never listed, so step 3 differs: inside the package's own `os.Root`
(opened and checked as above) every real directory first gets owner `rwx` back, parents before
children and links never followed; then the snapshot's entries are removed in reverse path order,
each only when its directories are real directories under the byte-exact recorded names and its
leaf is of the recorded type under its recorded name (a file whatever its content, a link as a
link whatever its target, a directory only when empty); then empty unlisted directories are
pruned and the package directory removed. Anything left is foreign and is kept: the job fails
`install.package_changed` ("the installed package holds entries it did not install; they were
kept"), or `copy.io_failed` when a recorded entry could not be removed, the mark is cleared and
the record kept, so the same delete completes once the foreign entries are gone. What remains
stays unsealed (owner `rwx` on its directories). The in-use question also counts any binary a
live instance runs from below the package path, so an entry point the script built is in use too.
A package in a WSL distro is deleted through the helper ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).

## 20. Install packages: descriptor, scripts and snapshots

An **install package** is a binary package whose archive carries `op-package.json`
([§14](#14-archive-compatibility)): a platform, optionally an `sh` install script, and the entry
points a runtime may start. It exists for engines that are Python environments rather than single
executables (vLLM, SGLang): thousands of files with absolute paths baked into their launch
scripts, which must be built where they will run. The target verifies the unpacked files, runs
the script at the final path, seals the result read-only, records a snapshot of it and verifies
that snapshot before it starts an entry point, natively on Linux and macOS and inside a WSL
distro of a Windows agent
([ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)).
A binary package without the descriptor (a **legacy** package) and every model behave as before.

**The trust model: a script is as trusted as the account it runs as.** An install script, and the
package it builds, is trusted exactly as far as the account it runs as: the agent's account
natively, `runtime_wsl_user` in WSL. That is the trust level every runtime workload already has
([Agent runtime §3.8](agent-runtime-manager.md#38-execution-modes-wsl2)). A script, or a started
entry point, can therefore write anything that account can write, natively including the install
ledger and its snapshots, other installed packages and the WSL helper, and it can undo the seal;
a process it detaches with `setsid` survives the kill of its process group and keeps running. The
start check does **not** defend against a malicious package. Whether a package is trustworthy is
the operator's decision, made by turning `install_allow_scripts` on and by controlling what is
uploaded to the storage servers. What the seal, the snapshot and the start check do guarantee: an
installed tree changed after its install, by another account, by an accident or by bit rot, does
not start, and the change is visible in the gateway. The WSL helper and the ledger's WSL records
are bookkeeping, not a security boundary. Separate accounts for scripts and runtimes are out of
scope.

### 20.1 What the descriptor limits

| Package | Install | What may start (under `runtime_allow_installed_binaries`) |
|---|---|---|
| Legacy binary (no descriptor) | As in [§16.4](#164-the-target-pulls-verifies-and-installs), natively only | Every file its record marks executable, verified against the archive file list ([§18](#18-installed-binaries-the-local-opt-in)) |
| Descriptor, no script | As in §16.4, natively or into a WSL root; the record keeps the descriptor | Only its declared entry points, verified against the archive file list (in WSL through the helper). One that declares none has nothing startable, natively and in WSL: a descriptor written only to tag the platform must list the entry points too |
| Descriptor with a script | §16.4 up to the extraction, then the scripted steps below | Only its declared entry points, verified against the snapshot |
| Model | As in §16.4, natively or into a WSL root | Nothing (models are never started) |

The descriptor is part of the archive, so it is covered by the archive hashes and the package
digest, and the gateway cannot change it after ingest. The target reads its **own** copy: from the
tree it extracted natively, or for a WSL target from the verified staged archive, whose descriptor
entry must carry the listing's SHA-256. The gateway's stored copy ([§7](#7-the-storage-catalog))
serves display and copy-target matching only. The agent checks the platform only for a scripted
package; a script-less package's platform is matched by the gateway ([§16.1](#161-creating-copies)).
`network` is informational: the portal shows it, nothing enforces it, and a script may use the
network.

### 20.2 The scripted install, natively

`server-agent/internal/install/finalize.go` and `script*.go`. After the pull, the verification and
the extraction of [§16.4](#164-the-target-pulls-verifies-and-installs):

1. **Gates, before anything moves.** `install.scripts_not_allowed` unless the effective opt-in is
   on (`install_allow_scripts`, an install binaries directory configured; never natively on
   Windows, where scripts are always refused); `install.platform_mismatch` unless the descriptor's
   platform equals the host's (a host that is none of the four platforms matches nothing);
   `install.script_root_refused` while the agent runs as uid 0; `install.ledger_unavailable`
   without a ledger.
2. **Pending, then rename.** Under the install lock the ledger record is written pending with
   phase `scripting` (`Begin`), and the tree is renamed onto its final path
   (`<install_binaries_dir>/<name>/<version>`), because a venv bakes that path into its files.
   A pending record never permits and is never listed.
3. **The script** runs as `/bin/sh ./<install_script>` with the final path as its working
   directory, as the agent's account, in its own process group, with network access and exactly
   this environment: `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`, `HOME`
   (inherited, else the account's home directory from the user database, else `/`), `LANG=C.UTF-8`, `TMPDIR`
   (inherited, else `/tmp`), `OP_INSTALL_DIR` (the final path), `OP_PACKAGE_NAME`,
   `OP_PACKAGE_VERSION`, `OP_PLATFORM`, and the storage mirror's environment
   ([Storage Mirror §6](storage-mirror.md#6-client-configuration)): with a mirror client
   configured, `OP_MIRROR_URL`, `OP_MIRROR_PYPI_URL`, `OP_MIRROR_PIP_INDEX_URL`, `PIP_INDEX_URL`,
   `PIP_EXTRA_INDEX_URL`, `UV_DEFAULT_INDEX`, `UV_INDEX` and `UV_INDEX_STRATEGY`, and for a profile
   with such sources `OP_MIRROR_HUGGINGFACE_URL`, `OP_MIRROR_FILES_URL`, `HF_ENDPOINT` and
   `HF_HUB_DISABLE_XET=1`, all pointing at the local forwarder; `OP_MIRROR_PIP_INDEX_URL` and `OP_MIRROR_CA_FILE` are always present, empty
   without a mirror (`OP_MIRROR_CA_FILE` is always empty). Its stdout and stderr go to one
   bounded tail (the last 16 KiB of UTF-8), reported with every report while it runs (phase
   `scripting`) and with the outcome. It is bounded by `install_script_timeout` (default `2h`,
   `1m` to `24h`) and by the job's cancel: either sends the process group SIGTERM and SIGKILL
   5 s later, the group is killed again once the shell exited, and the log gets 2 s to drain. A
   non-zero exit or a script that cannot start is `install.script_failed`, a timeout
   `install.script_timeout`, a cancel `cancelled`.
4. **Seal.** Every node of the tree except links, the package directory included, loses its
   write bits (`Seal`: mode `&^ 0222`, every child before its directory). The chmod keeps
   only the permission bits, so **setuid, setgid and sticky bits are cleared** too. Sealing comes
   before the snapshot because it changes every node's change time: a snapshot taken first would
   leave every cached hash stale at the first start.
5. **Snapshot.** The tree is walked without following links (`TakeSnapshot`, at most 200,000
   entries, else `install.snapshot_too_large`): each entry's slash-separated path, type (`file`,
   `dir`, `symlink`), permission bits after sealing, and a file's size and SHA-256 or a link's
   target verbatim. Symlinks are allowed (a venv's `bin/python` points at the system
   interpreter), and a target outside the tree is accepted as operator-trusted; a special file
   (FIFO, socket, device), or a package directory that is no longer the renamed one, is
   `install.script_failed`. Every declared entry point must be an executable regular file of the
   snapshot, else `install.entrypoint_missing`. The **snapshot digest** is the lowercase hex
   SHA-256 over the entries sorted by path, each framed by length (`install.SnapshotDigest`, the
   one implementation the native agent and the WSL helper share): the type, the path, then the
   permission bits as a big-endian uint32 and the size as a big-endian uint64, then the last field
   (a file's SHA-256, a link's target, empty for a directory); each of the three string fields is
   its byte length as a big-endian uint64 followed by its bytes. No byte of a name (Linux allows
   LF and other control characters) can pass for a separator. Equal packages may yield different digests (a script that downloads
   is not reproducible), so the digest is compared only with the same install.
6. **Record and commit.** The snapshot is stored beside the ledger and its digest set on the
   pending record (`SetSnapshot`, [§17](#17-the-install-ledger)), then the record is committed and
   the job reports `done` with `snapshot_digest`.

Any failure from step 3 on unseals and removes the tree at the final path and drops the pending
record (`discardScripted`); the staged archive is removed with the job. An agent that stops
cleanly mid-script does the same and keeps the staging, so the job, still in the document, runs
again after the restart. A crash leaves the pending `scripting` record, whose tree the reconcile
at the next start removes ([§17](#17-the-install-ledger)); the job reports
`install.script_interrupted` and is not run again. A script never runs in place a second time:
a new version is a new package, and reinstalling is a delete plus a copy.

### 20.3 Starting an entry point

Natively the start rule is that of [§18](#18-installed-binaries-the-local-opt-in): only entry
points may start, a snapshot package is checked against its snapshot (the sealed permission bits
included, so a restored write bit is `file changed`), and the check runs off the event loop on a
result at most 30 s old. A **WSL spec** under the same opt-in is permitted without a `wsl://`
allowlist entry when its binary is a declared entry point of a committed WSL package of the
spec's distro and the last off-loop helper verification of that package ended at most 30 s ago
(`permitInstalledWSL`, [Agent runtime §3.8](agent-runtime-manager.md#38-execution-modes-wsl2)). On
the loop nothing calls into the distro and nothing is stat'ed (the file is inside the distro):
only the deleting mark and the result's age are checked. Otherwise the instance waits in the
verifying state while a goroutine runs the WSL verification (pending records of that distro are
reconciled first, then the helper verifies the package with the hash cache the agent keeps for
it), which **may start the distro**. The other WSL rules (user, work directory, execution mode)
apply unchanged, and the verified entry point's directory counts like an allowlisted binary's for
`runtime_allow_binary_dirs`. A legacy WSL record has no startable entry points.

The spec's distro must be spelled **exactly** as in the configured `install_wsl_roots` entry: a
WSL record keeps the configured spelling, and the lookup compares it byte for byte, so a spec that
names the distro in another case is not an installed entry point (it then needs a `wsl://`
allowlist entry like any other binary). Every start whose last result has aged past 30 s verifies
again, so a WSL spec that waits for RAM or VRAM asks for a helper verification about every 30 s
while it waits (natively the same wait costs a warm stat check).

### 20.4 WSL install targets

**Configuration** ([§4](#4-agent-directories)): `install_wsl_roots` names one root per distro,
`wsl://<distro>/<absolute clean path>`, holding `binaries/<name>/<version>/`,
`models/<category>/<name>/` and its own `.staging/`; `install_wsl_helpers` names the helper of
each root's distro. A root requires `runtime_wsl_exe`, a non-root `runtime_wsl_user` and the
native install directory of at least one kind, and at most 8 roots are accepted (native plus 8
WSL targets is the gateway's limit of copy targets per agent; it drops a longer list whole), because
**staging stays native**: a WSL copy of a
kind needs the native install directory of that kind (`copy.kind_not_configured` otherwise), the
pull, its reservation and its resume run there unchanged, and only the verified bytes are
streamed into the distro.

**The helper** is the Linux build of `op-ai-server-agent` placed inside the distro and run as
`wsl.exe -d <distro> -u <runtime_wsl_user> --cd / --exec <helper> install-helper <cmd> [--root
<root>] ...` (`internal/installhelper`). It holds no state and reads no configuration file; the
ledger, the snapshots and the hash cache stay on the Windows side and are passed in. Every
archive, tree, snapshot, seal, removal and verification step it runs is the same Go code as
natively. Its stdout is exactly one JSON object, `{"ok":true,...}` or `{"ok":false,"code",
"message"}` with a fixed English message; larger inputs travel on stdin behind a header framed as
a 4-byte big-endian length (1 byte to 128 MiB) plus strict JSON. It refuses every command but
`version` as uid 0 (`helper.root_refused`), validates the root it is given and refuses any path
outside it (`helper.bad_path`), and computes every path inside the root from validated segments.

| Command | Does |
|---|---|
| `version` | Answers the protocol (exactly `1` is required), the distro's platform (`linux-<arch>`) and the helper's `features` (`mirror_env`, `mirror_config`, `mirror_env_hf`, `mirror_setup_apt_oci`; a helper that lacks one of the first two gives the storage mirror's config state `helper_outdated` and that distro no mirror environment, one that lacks `mirror_env_hf` gets the pypi names only and offers no `mirror-setup --hf`/`--no-pypi`, and one that lacks `mirror_setup_apt_oci` offers no `mirror-setup --apt`/`--oci`/`--docker`; with it the binary's `mirror-setup` takes those flags and writes the version 3 state, [Storage Mirror §8](storage-mirror.md#8-system-setup-mirror-setup)) |
| `statfs` | Total and free bytes of the root |
| `extract`, `model-put`, `assemble` | Extract the streamed archive against the entry listing into `<root>/.staging/<job>/tree`, write a model file while hashing it, assemble the model tree |
| `probe`, `rename` | Tell whether the final path or the staged tree exists; rename the tree onto the final path |
| `run-script` | Run the script exactly as natively, with the environment the helper computes, plus the storage mirror's entries the caller passes (only the mirror names, `OP_MIRROR_URL`, `OP_MIRROR_PYPI_URL`, `OP_MIRROR_PIP_INDEX_URL`, `OP_MIRROR_CA_FILE` (empty only), `PIP_INDEX_URL`, `PIP_EXTRA_INDEX_URL`, `UV_DEFAULT_INDEX`, `UV_INDEX`, `UV_INDEX_STRATEGY`, `OP_MIRROR_HUGGINGFACE_URL`, `OP_MIRROR_FILES_URL`, `HF_ENDPOINT` and `HF_HUB_DISABLE_XET` (`1` only), the last four only by a helper that lists `mirror_env_hf`, which is why the Windows agent passes them only to such a helper; the hooks left out are set empty); the caller must pass `OP_PACKAGE_NAME`, `OP_PACKAGE_VERSION` (matching the path) and `OP_PLATFORM` (the helper's own platform, else `install.platform_mismatch`), and `--job`, whose staging `<root>/.staging/<job>` must exist: while the script runs its process group is recorded there (`script.pid`: group id, start time, session, boot id; removed when `run-script` returns). EOF on stdin is cancel (`helper.cancelled`), the helper enforces `--timeout` itself and kills the script's process group; a run whose cancel mark exists never starts the shell |
| `cancel` | Stop the job's script without relying on `run-script`'s stdin: create the cancel mark (`script.cancel`), then send the recorded group SIGTERM and SIGKILL 5 s later, answering once no live process is left in it (a group still alive 5 s after SIGKILL is `copy.io_failed`). A record of another boot, or whose group leader is now another process (its start time differs) or whose group has no live member in the recorded session, is stale and signals nothing, so a reused PID is never signalled; no staging or no record answers `{}` (idempotent), a malformed record is `helper.protocol` |
| `seal-snapshot` | Seal, snapshot, check the entry points; answers the entries, the digest and per-file stat keys |
| `verify` | Verify a package in `snapshot` mode or `archive` mode (a script-less package against its archive file list, no links) with the agent's stat keys as the hash cache; answers verified, the class, what it re-hashed and fresh stat keys |
| `remove` | Remove a job's staging, or a package in `snapshot`, `archive` or `tree` mode (`tree` only for an interrupted script) |
| `staging-list` | List the root's staging entries, so stale ones are swept |
| `mirror-config` | Write the storage mirror's user-level `pip.conf` and `uv.toml` under the running user's `$HOME` (header `{pip_conf, uv_toml}`) or remove the owned ones (`{remove:true}`); takes no root. A file the user owns is never touched. Answers `{files, setup}` (each file's state, and `/etc/op-ai-mirror/state.json` verbatim or `null`); a partial failure is `copy.io_failed` carrying `failed` ([Storage Mirror §7](storage-mirror.md#7-wsl-distros)) |

**Status.** Every minute (`WSLStatusInterval`, on its own goroutine, never on the telemetry loop)
the agent checks each target: `wsl.exe --list --running --quiet`; when the distro is not
running, `--list --quiet` tells a stopped distro from one that does not exist; only for a running
distro it calls `version` and then `statfs`, each call bounded at 10 s. A failing running list
(`wsl.exe` may exit non-zero when nothing runs) counts as "not running": `--list --quiet` then
decides, so a listed distro reports `stopped` and is never addressed (a distro that does run
meanwhile shows `stopped` until the next check; a copy to it still runs). The status reported in the
target's row is `ok`, `missing` (the helper cannot be executed: exit 127 or "No such file or
directory", also a dynamically linked build whose loader is missing), `version_mismatch` (another
protocol), `unavailable` (any other failure, a distro that does not exist, a refused
`runtime_wsl_user`, an older agent binary that does not know `install-helper`, and before the
first check) or `stopped`; `last_status` is the status of the last check that reached the running
distro. A stopped distro keeps its last platform and space; `missing` and `version_mismatch`
clear them, a distro that is gone clears everything. The row's `allow_scripts` is
`install_allow_scripts` on and `runtime_wsl_user` not refused.

**When the agent calls into a distro (the VM-boot rule).** Telemetry, the status check, the
binary inventory and the background re-verification **never start the WSL VM**: they act only on
a distro the running list shows. Only a copy job admitted for that target, a delete of a package
there and the start of a spec in that distro may start it, and only that distro. One residual
remains: a distro that stops between the running list and the following helper call (in the
status check, the inventory or the re-verification) is started again by that call.

**A WSL copy** (`finalize_wsl.go`):

1. **Admission**, under the installer's apply lock and from cached state only (no helper call
   there): the target must be configured (an exact name, else a case-insensitive match; otherwise
   `install.wsl_target_unknown`), its helper `ok`, or `stopped` with `last_status` `ok` (otherwise
   `install.wsl_helper_unavailable`), and a ledger must exist.
2. **Preparation**, in the job's goroutine: a stopped target gets `version` first, which starts the
   distro and must answer the exact protocol (bounded at 1 minute); the distro's pending records
   are reconciled; `statfs` and a space reservation keyed `wsl:<distro>` for the staged plus
   unpacked bytes follow (`install.no_space`, `install.space_unknown`), so a full root fails after
   admission rather than at it.
3. **Pull and verify natively**, as in §16.4; the descriptor is read from the staged archive; a
   scripted package is checked (`install.scripts_not_allowed`, `install.platform_mismatch` against
   the helper's platform, `install.script_root_refused` for a refused user).
4. **Into the distro.** `extract` (or `model-put` per file and `assemble`), then `probe`: an
   existing final path is `install.target_exists` before anything is recorded. `Begin`, `rename`
   (a rename without an answer is decided by `probe`), then for a scripted package `run-script`
   (bounded by `install_script_timeout` plus a 1-minute grace on this side; cancel closes the
   helper's stdin first, then ends `wsl.exe` after a grace, because ending `wsl.exe` alone sends the
   Linux process no signal; a `run-script` that ended without an answer, by a cancel, this side's
   bound or a lost `wsl.exe`, is followed by the helper's `cancel` for the job, bounded at 30 s,
   so the script is stopped whether or not the stdin EOF reached it) and `seal-snapshot`, whose stat keys seed the agent's hash cache for
   the package, then `SetSnapshot` and `Commit`.
5. Any failure after the rename removes the tree through the helper and drops the record; a
   removal that fails keeps the record pending for the reconcile. When the helper's `cancel`
   failed, the script may still run, so nothing is removed and the record stays pending (with its
   staging) for the reconcile.

**The reconcile of a distro** runs at the first call into it that may start it (a copy, a delete,
a start), never at agent start. For each pending record of that distro `probe` decides: the rename
never happened, so the record is dropped; the tree is at the final path, so a `scripting` record
has its script stopped first (`cancel`: it may still run in the distro after an agent restart,
since ending `wsl.exe` does not stop it; a failed `cancel` keeps the record pending) and then its
tree removed (`remove` in `tree` mode, reported `install.script_interrupted`), and any
other record is verified in `archive` mode and committed or dropped with the disk untouched; no
answer keeps it pending. Then staging that belongs to no job is swept (`staging-list`).

**Bounds.** A start's helper verification is bounded at 30 minutes; the binary inventory checks a
running distro's package without the reconcile, bounded at 2 minutes; each removal at 2 minutes.

**Deletion in WSL** takes the distro's lock, reconciles the distro, marks the record deleting,
asks the runtime for live instances that run any `wsl://` path of the same distro (compared
case-insensitively) below the package path (`install.package_in_use`), then has the helper remove
the package in the record's mode (`snapshot` or `archive`, never `tree`), with the same foreign
entry rule as natively (`install.package_changed`), bounded at 2 minutes, and finally removes the
record.

### 20.5 Re-verification and the gateway witness

**On the agent.** The prewarm goroutine runs the re-verification after every prewarm, at start, on
every ledger change and every 10 minutes (`Ledger.Reverify`). Each committed native snapshot
package is checked against its snapshot through the snapshot hash cache (only files changed since
they were hashed are read again); a success seeds the fresh result of its entry points, so a start
in the next 30 s needs no check of its own, a failure drops them and recomputes the digest from the
disk. Then the WSL snapshot packages of every **running** distro are checked through the helper;
a stopped distro is skipped, and a failed WSL check stores no digest. A start's full verification
and a WSL start's or inventory's helper verification store their result too. Records being deleted
are skipped. The result is the package's **verification** `{state: ok|failed, class, at}`, where
`at` is since when that result holds (a later check with the same result keeps it), plus the
recomputed `snapshot_digest`; a change signals the installed inventory, which reports both
([§19](#19-installed-packages-and-their-deletion)). Script-less packages carry no verification
state. The state is kept in memory: after a restart the first result signals once per snapshot
package.

**In the gateway** (migrations 131 and 132): the install job keeps the `snapshot_digest` of its
`done` result, and each installed row keeps the reported `target`, `snapshot_digest` and
verification. The installed-package DTO adds `install_snapshot_digest` (the install job's digest,
looked up only for a row that carries a witness) and `state_changed`, true when the verification
failed or both digests are non-empty and differ; the portal shows it as **State changed**. The
witness is **display and audit only**: it never permits or blocks a start, never feeds a copy
verdict and never gates a delete, which the agent decides from its own ledger alone.

### 20.6 Known limitations

- **The trust model above:** a malicious package or script is not contained, a script can undo the
  seal and write the ledger natively, and a `setsid` process outlives the group kill.
- **Sealing clears setuid, setgid and sticky bits.** A package that needs one of them does not work
  as an install package.
- **A half-removed tree stays unsealed.** After `install.package_changed` the remainder keeps the
  owner `rwx` the delete gave its directories.
- **WSL distro spelling.** A spec must name the distro exactly as the configured root does
  ([§20.3](#203-starting-an-entry-point)).
- **WSL starts cost a helper call while they wait.** A WSL spec waiting for RAM or VRAM re-verifies
  through the helper about every 30 s.
- **A delete during a re-verification** can leave a transient `failed` verification state for the
  package being removed, as natively.
- **The last WSL verdict is memory only.** The binary inventory lists the entry points of a
  stopped distro as allowed (with their last version) unless the last check of the package failed;
  that memory does not survive an agent restart, so a tampered package of a stopped distro is listed
  allowed again until the distro runs and is checked. A start still verifies it.
- **A cold WSL package can be listed unallowed.** The inventory's helper check is bounded at
  2 minutes; a package whose cold verification takes longer is listed unallowed until a start or the
  re-verification warms its cache.
- **The VM-boot residual:** a distro that stops between the running list and a helper call is
  started by that call.
- **A slow first verification can time a request out** (its admission timeout keeps running).
- **The past-pull exemption is memory only** ([§16.3](#163-network-path-and-transport)): after a
  gateway restart a running copy's phase is unknown until its target reports again, so a source
  server deleted in that window fails the copy (`job.server_deleted` is permanent) and the target
  stops its running script.
- **A WSL copy reads its archive once more.** The descriptor is read from the staged archive by
  inspecting the whole archive natively before it is streamed into the distro, a full extra read
  for a multi-GB package.
- **A WSL tree can be left unrecorded** without anything being deleted: a cancelled `rename`
  whose helper still runs can complete after the settling `probe` saw "not done" and the record
  was dropped, and a root on a mount point that is not mounted makes the reconcile's `probe` see
  neither path, so the record is dropped and the tree reappears with the mount. Such a tree
  cannot be deleted from the portal, and a copy of the same package there fails
  `install.target_exists` until an operator removes it.
- **Snapshots are held in memory.** Every committed snapshot is decoded at open and kept with an
  index for verification: of the order of 80 MB for a 200,000-entry package, plus about 40 MB
  of helper stat keys for a WSL package.
- **A downgrade below 0.29.0 moves a v2 ledger aside** (it reads `"version":2` as unknown), and
  its records are then gone for that agent. After an upgrade again the moved-aside ledger stays
  aside, and the snapshot files beside it, which no current record names, are removed at open.
- **An agent before 0.29.0** receives a script-less descriptor package natively (with a platform
  warning in the portal) and installs it as a plain archive: every executable file of it may start
  there, not only its declared entry points. A script package is never offered to it.

## 21. Operator notes

- **Install directories belong to the agent's account.** `install_binaries_dir` and
  `install_models_dir` must be writable only by the account the agent runs as (and
  administrators): verification before every start does not defend against another local writer
  ([§18](#18-installed-binaries-the-local-opt-in)). On Unix the agent warns at start about a
  group- or world-writable install directory; on Windows set the ACL yourself (SYSTEM,
  Administrators, the agent's account), especially for a directory directly under a volume root.
- **Stop instances before deleting a model they use.** A model delete does not check running
  instances ([§19](#19-installed-packages-and-their-deletion)).
- **A binary without `work_dir` runs in its package directory.** Files it writes there are
  unlisted, so the next start of the package fails with `unexpected file` (unlisted files and
  links in a package are refused; unlisted real directories are allowed). Give such a server a
  `work_dir` outside the package.
- **Renamed package files fail closed.** A package file renamed to another case, or a non-ASCII
  name an HFS+ volume stored NFD-normalized, no longer matches the recorded name byte for byte and
  is refused as unexpected. APFS, ext4 and NTFS keep the name as written.
- **Model directories that differ only in case.** A model whose file paths spell one directory
  two ways (`Foo/a` and `foo/b`) is accepted, but on a case-insensitive volume both land in one
  directory. If the agent crashes between that model's rename and its commit, the reconcile sees
  the real name, drops the pending record (fail closed) and the job reports
  `install.target_exists`; the package is then not in the ledger and is removed on the host.
- **A case-only change of the configured install directory** on macOS or Windows (for example
  `D:\Models` to `D:\models`) makes the existing records undeletable: the recomputed package path
  no longer equals the recorded one byte for byte and the delete fails `copy.invalid_job` (fail
  closed). Keep the configured spelling, or restore it to delete.
- **Windows:** an installed binary must end in `.exe` (any case); `.bat` and `.cmd` scripts are
  refused, even with a perfect ledger entry. Every `.exe` of a binary package counts as
  executable there, also from a ZIP made on Windows (no Unix mode bits); a package installed
  before that rule needs a delete and a new copy for its `.exe` files to be listed.
- **Deletion removes only byte-exact ledger names.** A foreign file with a differently cased name
  (for example `LIB.so` that replaced `lib.so` on a case-insensitive volume) survives the delete,
  and so does the directory holding it.
- **A committed record whose tree was removed by hand** stays listed, so a new copy of the same
  package is refused as already present (and one that reached the agent would fail
  `install.record_failed`, the record still holding the path). Delete the installed package in
  the portal: the path is gone, so the delete only drops the record.
- **Replacing a package** means deleting the installed one first: a copy never overwrites
  (`copy.collision`, or `install.target_exists` on an agent without the inventory). The same holds
  for an install package: a script never runs in place again.
- **Turn on `install_allow_scripts` only for packages you trust.** A script and the package it
  builds run with the full rights of the agent's account (natively) or of `runtime_wsl_user` (in
  WSL), and the start check does not contain a malicious package ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). The agent refuses
  scripts while it runs as root; give it an unprivileged account.
- **A sealed tree is read-only for its own account too.** An engine that writes caches into its
  install directory at run time gets a permission error there; have the script prepare what it
  needs (for example precompiled bytecode) or point the cache elsewhere through the runtime
  spec's `env`. A write bit restored by hand on an entry of the tree makes the next start fail
  `file changed`.
- **Name the distro exactly as configured.** A WSL spec starts an installed entry point only when
  its distro is spelled byte for byte like the `install_wsl_roots` entry
  ([§20.3](#203-starting-an-entry-point)).
- **Keep the WSL helper current.** Place the current static Linux build of the agent at the
  `install_wsl_helpers` path and replace it when the agent is upgraded: another protocol reads as
  `version_mismatch` and an older binary as `unavailable`, and neither target is offered.
- **`install.package_changed` after a delete** means something not recorded by the package's
  snapshot is in its directory. The delete removed the package's own entries and kept the rest;
  remove the leftovers on the host and run the delete again.

## 22. Failure and restart behaviour

| Event | What happens |
|---|---|
| Agent restart during an upload, import or copy | The job stays in the document; the agent resumes from the checkpointed hash state of its staged bytes ([§10](#10-chunked-uploads), [§16.4](#164-the-target-pulls-verifies-and-installs)) |
| Agent crash between a copy's rename and its done report | The pending ledger record is reconciled at start; the job reports `done` ([§17](#17-the-install-ledger)) |
| Agent crash during an upload's or import's install | The intent file in staging is recovered at start ([§10](#10-chunked-uploads)) |
| A job leaves the document (cancel, failure, package deleted) | The worker stops, staging is removed, a partial install is undone; a served grant cuts its responses |
| Gateway restart | Live progress resumes with the next report; the sweeper measures silence from the process start; documents of servers with an underivable running copy are held instead of omitting it ([§8](#8-the-transfer-document-and-reports), [§16.3](#163-network-path-and-transport)) |
| Agent silent for 10 minutes | The gateway fails the running job (`job.agent_silent`); a done report arriving later for an upload or import starts a removal ([§12](#12-ingest-jobs-progress-and-history)), a late copy is listed among the installed packages |
| Corrupt or unreadable install ledger | Empty: nothing permitted or deletable through it, logged once, moved aside, never rebuilt from the disk ([§17](#17-the-install-ledger)) |
| A file of an installed package changes | The next start refuses (`file changed`); the inventory lists the binary as not allowed |
| A start while the package is being deleted | Refused as not installed ([§19](#19-installed-packages-and-their-deletion)) |
| Agent crash while an install script runs | The reconcile removes the tree at the final path; the job fails `install.script_interrupted` ([§17](#17-the-install-ledger)); in WSL at the first call into the distro |
| Agent stopped cleanly while an install script runs | The script's process group is killed, the tree removed and the staging kept; the job runs again after the restart ([§20.2](#202-the-scripted-install-natively)) |
| A file of a snapshot package changes, or a write bit returns | The next start refuses (`file changed`, `unexpected file`, `link changed`); the re-verification reports `failed` and the portal shows "State changed" ([§20.5](#205-re-verification-and-the-gateway-witness)) |
| The source of a copy disappears while its install script runs | The copy is past its pull and keeps running without its source ([§16.3](#163-network-path-and-transport)) |
| A WSL distro is stopped | Telemetry, the inventory and the re-verification leave it stopped and keep its last state; a copy, delete or start for it starts it ([§20.4](#204-wsl-install-targets)) |
| The source endpoint of a copy changes (TLS flip, new address, new port) | A queued or running copy adopts it from the next document and continues at its next attempt with a `Range` request ([§16.3](#163-network-path-and-transport)) |

## 23. Error codes

Codes that appear on copy and delete jobs, in `copy-targets` and `copies` results, or as HTTP
errors of the routes above. The listener's HTTP status is given where it answers one.

| Code | Where | Meaning |
|---|---|---|
| `storage.copy_invalid` (400) | `copies` | The request fails validation (the message names the field) |
| `storage.package_not_ready` (409) | `copy-targets`, `copies`; also a per-target result | The package is not `ready` or its manifest is unreadable |
| `storage.copy_failed` | `copies` per target, and the route's default code | A store error for this target |
| `server.not_found` | per-target result, sweeper, cancel | The target is not one the caller may copy onto, or a server lost its role |
| `copy.target_not_configured`, `copy.kind_not_configured`, `copy.helper_unavailable`, `copy.platform_mismatch`, `copy.scripts_unsupported`, `copy.scripts_not_allowed`, `copy.already_present`, `copy.collision`, `copy.already_running`, `copy.no_network_path`, `copy.space_unknown`, `copy.space_insufficient` | verdict | [§16.1](#161-creating-copies) |
| `copy.target_not_configured`, `copy.scripts_unsupported` | job error (gateway) | The target agent withdrew `install_wsl_targets` (a WSL copy) or `install_scripts` (a script package) while the copy ran ([§16.1](#161-creating-copies)) |
| `copy.grant_unknown` (404), `copy.grant_expired` (410), `copy.unauthorized` (401), `copy.source_refused` (403), `copy.file_unknown` (404), `copy.source_changed` (409), `copy.range_invalid` (416), `copy.io_failed` (500) | storage listener | [§16.2](#162-queueing-grants-and-expiry) |
| `copy.grant_expired` | job error | The copy ran past its 24 h grant (gateway) or the listener answered 410 (target) |
| `copy.refused`, `copy.source_changed`, `copy.source_unreachable`, `copy.plaintext_refused`, `copy.tls_verify_failed`, `copy.size_mismatch`, `copy.hash_mismatch`, `copy.bad_response`, `copy.secret_missing`, `copy.invalid_job`, `copy.io_failed`, `copy.kind_not_configured` | job error (target) | [§16.4](#164-the-target-pulls-verifies-and-installs); on a delete, `copy.invalid_job` is a recorded path that no longer matches the configuration and `copy.io_failed` a file system error ([§19](#19-installed-packages-and-their-deletion)) |
| `install.target_exists`, `install.no_space`, `install.space_unknown`, `install.record_failed` | job error (target) | The final path exists; the volume is too full or cannot be read; the install, or a delete, could not be recorded in the ledger |
| `install.package_in_use`, `install.ledger_unavailable` | job error (target, `delete_installed`; `install.ledger_unavailable` also on a scripted or WSL copy) | A running instance uses a binary of the package (model files are not checked, [§19](#19-installed-packages-and-their-deletion)); the agent has no ledger |
| `install.package_changed` | job error (target, `delete_installed`) | A snapshot package holds entries its snapshot does not record; the package's own entries were removed, the foreign ones and the record kept ([§19](#19-installed-packages-and-their-deletion)) |
| `install.scripts_not_allowed`, `install.platform_mismatch`, `install.script_root_refused` | job error (target, copy) | The script opt-in is off (or scripts never run here, natively on Windows); the descriptor's platform is not the target's; the agent runs as uid 0, or `runtime_wsl_user` is refused ([§20.2](#202-the-scripted-install-natively)) |
| `install.script_failed`, `install.script_timeout`, `install.script_interrupted`, `install.entrypoint_missing`, `install.snapshot_too_large` | job error (target, copy) | The script failed to start, exited non-zero or left a special file; it ran past `install_script_timeout`; the agent crashed while it ran; an entry point is not an executable regular file of the result; more than 200,000 entries |
| `install.wsl_target_unknown`, `install.wsl_helper_unavailable` | job error (target, WSL copy) | No `install_wsl_roots` entry for the distro; the helper is not usable or gave no answer ([§20.4](#204-wsl-install-targets)) |
| `helper.bad_path`, `helper.bad_args`, `helper.root_refused`, `helper.protocol`, `helper.root_missing`, `helper.cancelled` | job error (target, WSL) | The WSL helper refused a path outside its root, malformed arguments, uid 0, a protocol violation or a missing root, or was cancelled |
| `archive.descriptor_invalid` | ingest and job error | `op-package.json` is malformed or does not match the archive ([§14](#14-archive-compatibility)) |
| `archive.format`, `archive.corrupt`, `archive.symlink`, `archive.special_file`, `archive.unsafe_path`, `archive.duplicate`, `archive.too_many_entries`, `archive.too_large`, `archive.listing_mismatch` | job error (target) | The archive is refused at extraction, or differs from the listing |
| `copy.package_deleted` | job (`cancelled`) | The package was deleted |
| `copy.secret_unavailable`, `copy.no_network_path` | job error (gateway) | A derivation failure outlasted the 5-minute grace |
| `copy.result_invalid` | job error (gateway) | The done report does not match the snapshot |
| `job.agent_silent`, `job.server_deleted`, `job.snapshot_invalid` | job error (gateway) | No report for 10 minutes; a server is gone; the snapshot is unreadable |
| `storage.installed_packages_unsupported` (409), `storage.installed_package_not_found` (404), `storage.installed_failed` (500) | installed-package routes | The agent does not declare `runtime_installed_binaries` and `storage_target`; the inventory does not list the package; a store error |
| `transfers.agent_features_pending`, `transfers.copy_derivation_pending` (503, `Retry-After: 1`) | `GET /api/agent/v1/transfers` | The document is held ([§8](#8-the-transfer-document-and-reports)) |

## 24. Storage mirror

A storage server with `mirror_dir` set also serves package indexes, Hugging Face repositories,
plain file downloads, apt archives and OCI registries to the AI servers: a pull-through cache on its storage listener (`/v1/mirror/{source}/{path...}`), reached through a
forwarder of each AI server's agent, filled on demand or by prefill runs, configured from the
portal's Mirror area and the mirror sections of the storage and AI server pages. It rides the
transfer document of [§8](#8-the-transfer-document-and-reports) (sections `storage.mirror` and
`mirror`, a report part `mirror`), uses the listener of [§9](#9-the-storage-listener) and the WSL
helper of [§20.4](#204-wsl-install-targets), and has its own NetBird family
(`op-gw-mirror-<storage server id>`). Everything else, from keys and the forwarder to
`mirror-setup`, the cache browser and the limits, is in [Storage Mirror](storage-mirror.md),
[ADR-140](../09-architecture-decisions.md#adr-140--the-storage-mirror-is-a-pull-through-cache-inside-the-storage-agent-reached-through-a-local-forwarder-with-per-ai-server-read-keys-source-types-are-agent-adapters-system-setup-is-a-one-time-manual-sudo-command),
[ADR-141](../09-architecture-decisions.md#adr-141--hugging-face-and-plain-files-join-the-storage-mirror-the-mirror-answers-hugging-face-resolve-itself-files-may-be-stored-unverified-only-through-a-descriptor-gated-core-path-and-the-cache-browser-is-a-requestresult-pair-of-the-transfer-document)
and [ADR-142](../09-architecture-decisions.md#adr-142--apt-and-oci-join-the-storage-mirror-apt-index-files-are-verified-against-the-stored-release-and-kept-under-their-by-hash-key-pool-files-against-a-bounded-index-of-the-held-packages-files-each-oci-source-gets-its-own-forwarder-port-from-a-gateway-assigned-offset-and-the-mirror-fetches-registry-pull-tokens-itself).

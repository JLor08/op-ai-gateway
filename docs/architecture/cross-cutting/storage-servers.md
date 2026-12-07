# Storage Servers: Roles, Rights, Storage Access and Disk Telemetry

Phase 1 of the storage-server feature: a server can carry the role `storage`
beside (or instead of) `ai`, the management right for it is separate from the
right to manage AI servers, a resource group can grant storage access
independently of routing, and the ServerAgent reports the volumes behind its
storage and install directories. This document describes what exists today.
Nothing is stored on or copied between servers yet; see
[§7](#7-planned-and-not-built) for the boundary.

Decision records: [ADR-131](../09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule)
(roles and the infrastructure rule) and
[ADR-132](../09-architecture-decisions.md#adr-132--storage-access-provisions-are-a-separate-set-and-never-grant-routing)
(storage-access provisions).

## 1. Server roles

`ai_servers.roles` ([migration 126](../reference/data-model.md#4-migration-history-127-migrations))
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
right of every named role.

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
whatever `resource_provisioning_enforce` says. In this phase the set is recorded
and editable; nothing yet consumes it to authorize a transfer.

## 4. Agent directories

The ServerAgent (0.28.0, feature `disk_telemetry`,
[Agent runtime §7](agent-runtime-manager.md#7-feature-negotiation)) takes four
optional absolute directories:

| Config key | Env | Kind on the wire |
|---|---|---|
| `storage_binaries_dir` | `OP_AGENT_STORAGE_BINARIES_DIR` | `storage_binaries` |
| `storage_models_dir` | `OP_AGENT_STORAGE_MODELS_DIR` | `storage_models` |
| `install_binaries_dir` | `OP_AGENT_INSTALL_BINARIES_DIR` | `install_binaries` |
| `install_models_dir` | `OP_AGENT_INSTALL_MODELS_DIR` | `install_models` |

They resolve from the file and the environment only; there is no flag form, and
a relative path is a startup error. In this phase they only drive disk
telemetry: the agent neither reads nor writes inside them.

## 5. Disk telemetry

Each telemetry sample may carry `disks[]`, one entry per volume:
`{volume, dirs, total_bytes, free_bytes, read_bytes?, write_bytes?}`. `dirs`
lists the kinds (never the paths) that live on the volume, `volume` is the
mount point or drive.

Agent side:

- Directories on one volume are merged into one entry.
- A directory whose volume cannot be resolved is reported as
  `volume = "unresolved:<kind>"`, one entry per kind, with no counters. The
  portal shows it as unknown rather than guessing.
- A failing or hung directory is skipped: each call is bounded by the collect
  timeout, so one stalled mount cannot delay the sample.

Gateway ingest (`internal/gateway/agent_ingest.go`) sanitizes the list before it
is stored in `server_telemetry_samples.disks_json`
([migration 127](../reference/data-model.md#4-migration-history-127-migrations),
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
  storage-only servers.
- The co-manager editor offers **Storage-Server verwalten**
  (`can_manage_storage_servers`).
- The resource-group provision editor has a **Storage-Zugriff** entry that reads
  and writes the storage provisions.

## 7. Planned and not built

The feature is intended to continue with a file catalog, upload,
import and copy between storage servers, and an install ledger. None of this
exists in Phase 1, and this document makes no statement about its behaviour.

# Storage servers — Phase 1 (roles, rights, storage access, disk telemetry) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A server can carry the roles `ai` and/or `storage`, a new co-manager right `can_manage_storage_servers` governs storage servers, server-infrastructure actions need the right of every role the server carries, resource groups gain a storage-access provision separate from routing, and every agent reports free space and disk activity for its configured storage/install directories.

**Architecture:** One migration adds `ai_servers.roles`, the new manager flag and a separate `resource_group_storage_provisions` table (routing code never reads it). The portal derives a per-server access record (AI side, storage side) once and builds four gates on it: `authorizeServer` (AI side, now also requires the `ai` role), `authorizeStorageServer`, `authorizeServerInfra` (all roles) and `authorizeServerView` (any role). The agent gets four directory settings and a gopsutil-based disk collector; the sample carries `disks`, the gateway persists them in `server_telemetry_samples.disks_json` and the portal's performance view draws them.

**Tech Stack:** Go (`gateway/backend` module `op-ai-gateway`, `server-agent` module `op-ai-server-agent`, gopsutil v4 `disk`), SQLite + Postgres + memory store, React/TypeScript/MUI (`gateway/frontend`).

**Spec:** `docs/superpowers/specs/2026-12-07-storage-servers-design.md` (§5.1, §5.2, §5.8, §5.9 storage/install directory settings only). Phases 2–4 (catalog/upload/HF import, copy jobs, install ledger) get their own plans and pull requests after this one merges.

Abbreviations: BE = `gateway/backend/internal`, FE = `gateway/frontend/src`, SA = `server-agent/internal`.

## Global Constraints

- Roles: exactly `ai` and `storage`; canonical order `ai, storage`; a server has at least one role. Stored as `ai_servers.roles text not null default 'ai'`, comma-joined in canonical order. Existing rows read back as `ai` only.
- `UpdateAIServer` (full-row) never writes `roles`; only `CreateAIServer` and the narrow writer `UpdateServerRoles` do.
- New manager flag `user_group_managers.can_manage_storage_servers integer not null default 0` — **default off** (unlike the older flags), also in the memory directory and in `DEFAULT_MANAGER_PERMS` (designer's call: a new write right is granted explicitly).
- `can_manage_servers` never grants storage management and `can_manage_storage_servers` never grants AI management.
- Server infrastructure (update, admin-group links, delete, energy config, agent token generate/revoke, NetBird key, certificate/HTTPS-switch overrides, resource-group membership, role changes) needs the right of **every** role the server carries; owners (`server_owners`) and `system` scope always pass. For an `ai`-only server behaviour is byte-identical to today.
- Anything not visible is `ErrServerNotFound` (404). A caller who can see the server (manages ≥1 of its roles) but lacks a role's right for an infra action gets the new `ErrServerRoleRightMissing` (403).
- Storage-access provisions live in their own table and never grant routing; routing provisions never grant storage access. A storage server in no resource group is visible only to its managers, regardless of `resource_provisioning_enforce`.
- Setting storage-access provisions requires managing the resource group **and** passing `authorizeStorageServer` on at least one storage-role server in it (system bypasses).
- Agent directory settings (`storage_binaries_dir`, `storage_models_dir`, `install_binaries_dir`, `install_models_dir`; env `OP_AGENT_STORAGE_BINARIES_DIR`, `OP_AGENT_STORAGE_MODELS_DIR`, `OP_AGENT_INSTALL_BINARIES_DIR`, `OP_AGENT_INSTALL_MODELS_DIR`) are file or environment only, **no flag form**, must be absolute when set. In this phase they only drive disk telemetry; nothing is read or written there.
- Disk wire kinds: `storage_binaries`, `storage_models`, `install_binaries`, `install_models`. The sample never carries the directory paths, only kinds and the volume's mount point / drive.
- Agent version bump to **0.28.0** (MINOR: new feature flag `disk_telemetry`), one bump for the branch; the five literal `"0.27.1"` pins in `SA/agent/features_test.go` move with it.
- Migrations 126 and 127 (re-check the highest number on `origin/main` before finalizing; serial PRs collide). ADRs from ADR-131 (re-check likewise).
- UI texts German with English i18n; "Storage-Server" stays the German term.
- Repo pitfalls: golangci-lint `fmt --diff` + `run` per Go module; `go generate` for `BE/tracing/routingstore_gen.go` and `BE/portal/api_tracing_gen.go` after interface changes; frontend `npm run format:check`, no ES2023 lib calls, no `toBeInstanceOf(Blob)`; typed errors for capitalised German messages; Postgres store subtests need `OP_AI_GATEWAY_TEST_POSTGRES_DSN` (provision like CI for Tasks 1 and 7); run `go test ./internal/archtest/...` yourself after new packages/imports.
- Commits in English with substantive bodies, no Claude co-author trailer. `docs/implementation-status.md` (branch-local) updated after each task.

## Review Focus

1. **Every existing `ai`-only server and every existing co-manager behaves exactly as before** — same list, same 404s, same rights for applications, tokens, NetBird, certificates. Pinned by Task 2 `TestAIOnlyServerAuthorizationUnchanged`.
2. **A `can_manage_servers` co-manager on a server that gains the `storage` role** can still manage its applications but can no longer rotate its agent token, delete it or change its roles without the storage right. Pinned by Task 2 `TestDualRoleServerInfraNeedsBothRights`.
3. **A storage-only server never shows up on the AI side**: not in `ListServers`, not routable, no application can be created on it. Pinned by Task 2 `TestStorageOnlyServerHiddenFromAISide` and Task 3 `TestCreateApplicationOnStorageOnlyServerNotFound`.
4. **Removing the `ai` role from a server that still has applications** is refused, not silently orphaning them. Pinned by Task 3 `TestSetServerRolesRefusesRemovingAIWithApplications`.
5. **A misconfigured or vanished directory** (not existing, permission denied, network mount gone) costs only that directory's disk entry: the sample is still sent and the other directories are reported; and an agent reporting `free > total` is dropped at ingest rather than drawn. Pinned by Task 6 `TestDiskCollectorSkipsFailingDir` and Task 7 `TestIngestDropsImplausibleDiskEntries`.

---

### Task 1: Store — roles, manager flag, storage-access provisions

**Files:**
- Create: `BE/routing/server_roles.go`, `BE/routing/server_roles_test.go`, `BE/store/sqlite_server_roles.go`, `BE/store/sqlite_storage_provisions.go`
- Modify: `BE/store/migrate.go` (append migration 126), `BE/routing/store.go` (`AIServer` :162, `ServerStore` :1494, `ResourceGroupStore` :3017), `BE/store/sqlite_routes.go` (`CreateAIServer` :19, every reader column list incl. `scanAIServer` :834), `BE/routing/memory_store.go` (`CreateAIServer` :277, `UpdateAIServer` :289, `copyAIServer` :2728, resource-group delete cascade :2202), `BE/store/models.go:74-82`, `BE/store/sqlite_user_groups.go` (:246, :279), `BE/portal/memory_directory.go` (:838-936), `BE/tracing/routingstore_gen.go` (regenerated)
- Test: `BE/store/conformance_test.go`, `BE/store/ai_server_column_parity_test.go`, `BE/store/server_narrow_writers_conformance_test.go`, `BE/store/sqlite_migration_test.go`

**Interfaces:**
- Produces:
  - `const ServerRoleAI = "ai"`, `const ServerRoleStorage = "storage"`
  - `func NormalizeServerRoles(in []string) ([]string, error)` — trim, lowercase, dedupe, canonical order; `ErrServerRolesEmpty` for none, `ErrServerRoleUnknown` for any other name (German typed errors).
  - `AIServer.Roles []string` and `func (s AIServer) HasRole(role string) bool` (empty `Roles` reads as `[ai]`).
  - `type ServerRolesStore interface { UpdateServerRoles(ctx context.Context, id string, roles []string) error }`, embedded in `routing.Store`.
  - `store.UserGroupManagerPerm.CanManageStorageServers bool`
  - On `ResourceGroupStore`: `SetResourceGroupStorageProvisions(ctx context.Context, rgID string, provisions []ResourceGroupProvision) error` (replace set in one transaction), `ResourceGroupStorageProvisions(ctx context.Context, rgID string) ([]ResourceGroupProvision, error)`, `ResourceGroupIDsByStorageProvisionTargets(ctx context.Context, kind string, targetIDs []string) ([]string, error)`.

- [ ] **Step 1:** Write `TestNormalizeServerRoles` (`[" Storage ","ai","ai"]` → `[ai storage]`; `[]` → `ErrServerRolesEmpty`; `["gpu"]` → `ErrServerRoleUnknown`) and `TestAIServerHasRoleDefaultsToAI`.
- [ ] **Step 2:** Write conformance tests (run on every driver):
  - `TestConformanceServerRolesDefaultAndNarrowWriter`: a created server without roles reads `[ai]`; `UpdateServerRoles(id, [ai storage])` reads back `[ai storage]`; a following full-row `UpdateAIServer` with `Roles: nil` leaves `[ai storage]`; unknown id → not-found error as other narrow writers.
  - `TestConformanceManagerStorageFlagDefaultsOff`: `SetUserGroupManager` → `CanManageStorageServers == false`; `SetUserGroupManagerPermissions` round-trips it.
  - `TestConformanceStorageProvisionsSeparateFromRouting`: storage provisions set on a group are not returned by `ResourceGroupProvisions`/`ResourceGroupIDsByProvisionTargets` and vice versa; replace semantics; cascade on resource-group delete.
  - Extend the `ai_servers` column parity/coverage lists and the narrow-writer conformance with `roles`.
- [ ] **Step 3:** Run `cd gateway/backend && go test ./internal/routing/ ./internal/store/ -run 'ServerRoles|ManagerStorage|StorageProvisions|ColumnParity|SchemaColumns|NarrowWriter'` — expect FAIL (undefined).
- [ ] **Step 4:** Implement: migration 126 `storage_servers_foundation` with `addColumnIfMissing` for `ai_servers.roles text not null default 'ai'` and `user_group_managers.can_manage_storage_servers integer not null default 0`, plus `create table resource_group_storage_provisions` shaped exactly like `resource_group_provisions` (migration 55: same columns, `unique(resource_group_id, target_kind, target_id)`, FK cascade, index on `(target_kind, target_id)`). SQL and memory implementations; memory `SetUserGroupManager` defaults the new flag to false; memory `UpdateAIServer` copies stored `Roles` back like `LANInterfaces`. Regenerate tracing wrappers (`go generate ./internal/tracing/...`).
- [ ] **Step 5:** Run the Step 3 command, then `go test ./internal/store/...` with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set — expect PASS on SQLite, Postgres and memory.
- [ ] **Step 6:** Commit `feat(store): server roles, storage-server manager flag and storage-access provisions`.

### Task 2: Portal access core and the four gates

**Files:**
- Create: `BE/portal/service_server_access.go`, `BE/portal/service_server_access_test.go`
- Modify: `BE/portal/service.go` (`authorizeServer` :5108, `ListServers` :4349, `GetServer` :4600, `UpdateServer` :4608, `SetServerAdminGroups` :4847, `ServerAdminGroupCandidates` :4908, `DeleteServer` :5000, `SetServerEnergyConfig` :5079, `ServerPerfHistory` :5150, `ServerAvailability` :5169, `ServerHardware` :5184, `validateAdminGroupIDs` :5226), `BE/portal/service_user_groups.go` (beside `serverManageGroupIDs` :144), `BE/portal/service_agent_tokens.go` (:26, :53, :68), `BE/portal/service_netbird_peers.go:107`, `BE/portal/service_certificates.go` (:2060, :2087), `BE/portal/service_resource_groups.go` (`SetResourceGroupServers` :640, `ResourceGroupServerCandidates` :712), `BE/portal/service.go` (beside `ErrServerForbidden`), `BE/gateway/portal_server_endpoints.go:469` (error table: `ErrServerRoleRightMissing` → 403)

**Interfaces:**
- Consumes: Task 1 `AIServer.HasRole`, `CanManageStorageServers`.
- Produces:
  - `func (s *Service) storageManageGroupIDs(ctx context.Context, principal auth.Token) (map[string]bool, error)` (via `manageGroupIDs` with `CanManageStorageServers`).
  - `type serverAccess struct { AI, Storage bool }` and `func (s *Service) loadServerAccess(ctx context.Context, principal auth.Token, id string) (routing.AIServer, serverAccess, error)` — system or owner → both true; else each side true when a linked admin group is in the matching manage set. A side is only meaningful when the server carries that role.
  - `authorizeServer` (unchanged signature): requires `HasRole(ai)` and `access.AI`.
  - `func (s *Service) authorizeStorageServer(ctx context.Context, principal auth.Token, id string) (routing.AIServer, error)` — `HasRole(storage)` and `access.Storage`.
  - `func (s *Service) authorizeServerInfra(ctx context.Context, principal auth.Token, id string) (routing.AIServer, error)` — every carried role covered; none covered → `ErrServerNotFound`; some → `ErrServerRoleRightMissing`.
  - `func (s *Service) authorizeServerView(ctx context.Context, principal auth.Token, id string) (routing.AIServer, error)` — any carried role covered.
  - `func (s *Service) manageGroupsForRoles(ctx context.Context, principal auth.Token, roles []string) (map[string]bool, error)` — intersection of the manage sets of the given roles; used by `validateAdminGroupIDs` (new `roles []string` parameter) and both candidate lists.
  - `func (s *Service) ListStorageServers(ctx context.Context, principal auth.Token) (ServerListResponse, error)` — servers with the storage role the caller manages on the storage side (system: all with the role).
  - `ServerDTO.Roles []string` (`json:"roles"`).
- Gate assignment: **view** — `GetServer`, `ServerPerfHistory`, `ServerAvailability`, `ServerHardware`, `AgentTokenStatus`; **infra** — `UpdateServer`, `SetServerAdminGroups`, `DeleteServer`, `SetServerEnergyConfig`, `GenerateAgentToken`, `RevokeAgentToken`, `RegenerateNetbirdKey`, `SetServerCertificateOverride`, `SetServerHTTPSSwitchOverride`, the added-server check in `SetResourceGroupServers`; every other existing `authorizeServer` caller stays on the AI gate. `ListServers` keeps its gathering and filters to `HasRole(ai)`.

- [ ] **Step 1:** Write table tests in `service_server_access_test.go` over a fixture with: an `ai` server, a `storage` server, an `ai,storage` server, all linked to one admin group; principals system, owner, AI-only co-manager, storage-only co-manager, both-rights co-manager, stranger:
  - `TestAIOnlyServerAuthorizationUnchanged`: on the `ai` server, every gate result equals today's `authorizeServer` result for every principal (owner/system/AI co-manager pass, others `ErrServerNotFound`), and `ListServers` returns it for exactly the same principals.
  - `TestDualRoleServerInfraNeedsBothRights`: AI-only co-manager → `authorizeServer` ok, `authorizeServerView` ok, `authorizeServerInfra` = `ErrServerRoleRightMissing`, `authorizeStorageServer` = `ErrServerNotFound`; both-rights co-manager and owner pass all.
  - `TestStorageOnlyServerHiddenFromAISide`: storage-only server → `authorizeServer` = `ErrServerNotFound` even for system and owner; absent from `ListServers` for everyone; present in `ListStorageServers` for system, owner and storage co-manager only.
  - `TestStorageRightNeverGrantsAISide` and the mirror `TestServerRightNeverGrantsStorageSide`.
  - `TestInfraCallersUseInfraGate`: `GenerateAgentToken`, `DeleteServer`, `SetServerAdminGroups` on the dual-role server by the AI-only co-manager → `ErrServerRoleRightMissing`; `GetServer`, `ServerHardware` → ok.
- [ ] **Step 2:** Run `cd gateway/backend && go test ./internal/portal/ -run 'ServerAccess|AIOnlyServer|DualRole|StorageOnly|NeverGrants|InfraCallers'` — expect FAIL.
- [ ] **Step 3:** Implement the access core and gates; switch the callers per the gate assignment; add the roles parameter to `validateAdminGroupIDs` (callers pass the server's roles, create passes the requested roles). Register `ErrServerRoleRightMissing` in the HTTP error mapping as 403.
- [ ] **Step 4:** Run the Step 2 command and the whole `go test ./internal/portal/ ./internal/gateway/` — expect PASS (existing tests unchanged).
- [ ] **Step 5:** Commit `feat(portal): role-aware server authorization and the storage-server gate`.

### Task 3: Create with roles, role changes, manager flag plumbing, HTTP

**Files:**
- Modify: `BE/portal/service.go` (`CreateServer` :4411, `CreateServerRequest`), `BE/portal/service_user_groups.go` (`ManagerPermissions` :1577, `PromoteManager` :1599, `SetManagerPermissions` :1636, `UserGroupDTO` :406 + `groupDTO` :834, `UserGroupMemberDTO` :472 + fill ~:1530), `BE/portal/service_applications.go` (`CreateApplication` :712), `BE/portal/api.go` (portal API interface) + `BE/portal/api_tracing_gen.go` (regenerated), `BE/gateway/portal_server_endpoints.go` (`handlePortalServers` :24, `handlePortalServerItem` :59), `BE/gateway/server.go` (route registration ~:1846), `BE/gateway/group_endpoints.go` (:52-65)
- Test: `BE/portal/service_server_roles_test.go`, `BE/gateway/portal_server_roles_endpoints_test.go`, `BE/gateway/group_endpoints_test.go`

**Interfaces:**
- Consumes: Task 2 gates, `manageGroupsForRoles`, `ListStorageServers`.
- Produces:
  - `CreateServerRequest.Roles []string` (`json:"roles"`; empty → `[ai]`). Non-system callers need a non-empty manage set for **each** requested role (`ErrServerForbidden` otherwise); admin groups are validated against `manageGroupsForRoles(roles)`.
  - `func (s *Service) SetServerRoles(ctx context.Context, principal auth.Token, id string, roles []string) (ServerDTO, error)` — `authorizeServerInfra` on the current roles; every newly added role needs the caller's right for it on one of the server's linked admin groups (owner/system pass) else `ErrServerRoleRightMissing`; removing `ai` while the server has applications → `ErrServerRoleInUse` (409); writes via `UpdateServerRoles`.
  - `ManagerPermissions.CanManageStorageServers`, `UserGroupDTO.CanManageStorageServers`, `UserGroupMemberDTO.CanManageStorageServers` (`json:"can_manage_storage_servers"`), `groupManagerRequest` field of the same JSON name.
  - Routes: `GET /api/portal/storage-servers` → `ListStorageServers`; `PUT /api/portal/servers/{id}/roles` body `{"roles":[...]}` → `SetServerRoles`; `POST /api/portal/servers` accepts `roles`.

- [ ] **Step 1:** Write service tests:
  - `TestCreateServerWithRolesNeedsEveryRight` (storage-only creator can create `[storage]`, not `[ai]` nor `[ai storage]`; AI-only creator the mirror; empty roles → `[ai]`).
  - `TestSetServerRolesRefusesRemovingAIWithApplications` (→ `ErrServerRoleInUse`, roles unchanged).
  - `TestSetServerRolesAddingStorageNeedsStorageRight` (AI-only co-manager → `ErrServerRoleRightMissing`; owner ok).
  - `TestCreateApplicationOnStorageOnlyServerNotFound` (→ `ErrServerNotFound`).
  - `TestManagerStorageFlagRoundTrip` (promote with the flag, read via member DTO, toggle via `SetManagerPermissions`).
- [ ] **Step 2:** Write endpoint tests: `TestStorageServersListEndpoint`, `TestServerRolesEndpointPut` (200 with roles in body; 409 on `ErrServerRoleInUse`; 403 on missing right; 404 for strangers), `TestGroupManagerRequestCarriesStorageFlag`.
- [ ] **Step 3:** Run `go test ./internal/portal/ ./internal/gateway/ -run 'CreateServerWithRoles|SetServerRoles|StorageOnlyServerNotFound|ManagerStorageFlag|StorageServersList|ServerRolesEndpoint|StorageFlag'` — expect FAIL.
- [ ] **Step 4:** Implement; regenerate `api_tracing_gen.go`.
- [ ] **Step 5:** Run the Step 3 command and the full `./internal/portal/ ./internal/gateway/` packages — expect PASS.
- [ ] **Step 6:** Commit `feat(portal): create servers with roles, change roles, storage-server manager flag`.

### Task 4: Storage-access provisions and storage visibility

**Files:**
- Create: `BE/portal/service_storage_provisions.go`, `BE/portal/service_storage_provisions_test.go`
- Modify: `BE/portal/service_resource_group_provisions.go` (extract the principal → target-ids-per-kind step of `provisionedRGsForPrincipal` :132 into a helper both use), `BE/portal/api.go` + `api_tracing_gen.go`, `BE/gateway/resource_group_endpoints.go` (`handlePortalResourceGroupItem` :93)
- Test: `BE/gateway/resource_group_storage_provisions_endpoints_test.go`

**Interfaces:**
- Consumes: Task 1 storage-provision store methods; Task 2 `authorizeStorageServer`, `storageManageGroupIDs`.
- Produces:
  - `func (s *Service) ResourceGroupStorageProvisionsView(ctx context.Context, principal auth.Token, id string) (ResourceGroupProvisionsViewDTO, error)` — same DTO and gate as `ResourceGroupProvisionsView` (:228).
  - `func (s *Service) SetResourceGroupStorageProvisions(ctx context.Context, principal auth.Token, id string, provisions []routing.ResourceGroupProvision) error` — `authorizeResourceGroup`, then (non-system) `authorizeStorageServer` must pass on ≥1 storage-role server in the group (`ErrStorageProvisionForbidden`, 403), then every target in `resourceGroupProvisionVisibleTargets` (`ErrResourceGroupProvisionTargetInvalid`), all before any write.
  - `func (s *Service) StorageVisibleServerIDs(ctx context.Context, principal auth.Token) (map[string]bool, error)` — storage-role servers the caller manages on the storage side ∪ storage-role servers in resource groups where the caller (user id, its user-tier and admin-tier group memberships, or service id) holds a storage-access provision. Independent of `resource_provisioning_enforce`. Consumed by Phase 2.
  - Routes: `GET`/`PUT /api/portal/resource-groups/{id}/storage-provisions` (PUT body `{"provisions":[{"kind":..,"target_id":..}]}` like `provisions`).

- [ ] **Step 1:** Write tests:
  - `TestStorageProvisionGrantsVisibilityNotRouting`: a user storage-provisioned into a group holding an AI server and a storage server sees the storage server in `StorageVisibleServerIDs`, and `AllowedServerIDs` (routing) does not include the AI server for them under `enforce=true`.
  - `TestRoutingProvisionGrantsNoStorageVisibility`.
  - `TestStorageServerOutsideGroupsVisibleToManagersOnly` under both `enforce=false` and `enforce=true`.
  - `TestStorageProvisionViaUserGroupAndService` (user-group membership and a service token).
  - `TestResourceGroupManagerWithoutStorageRightCannotSetStorageProvisions` (→ `ErrStorageProvisionForbidden`, nothing written).
- [ ] **Step 2:** Write endpoint test `TestStorageProvisionsEndpointRoundTrip` (GET/PUT, 403/404 mapping).
- [ ] **Step 3:** Run `go test ./internal/portal/ ./internal/gateway/ -run 'StorageProvision|StorageServerOutsideGroups|StorageProvisions'` — expect FAIL.
- [ ] **Step 4:** Implement (extract the shared principal-targets helper without changing `provisionedRGsForPrincipal` results).
- [ ] **Step 5:** Run the Step 3 command and the full portal/gateway packages — expect PASS.
- [ ] **Step 6:** Commit `feat(portal): storage-access provisions in resource groups`.

### Task 5: Portal UI — roles, storage-server section, manager flag, storage provisions

**Files:**
- Modify: `FE/api/servers.ts` (`PortalServer` :33, `CreateServerRequest` :257; add `listStorageServers`, `setServerRoles`), `FE/api/groups.ts` (:23-47, :109-124, :172-188, :264, :303), `FE/api/resourceGroups.ts` (add `resourceGroupStorageProvisions`, `setResourceGroupStorageProvisions`), `FE/components/ServerList.tsx` (`ServerList` :300; list columns :961-1060; sub-view actions :1080-1116; form ~:1290), `FE/components/views.tsx` (insert `storageServers` after `servers` :227), `FE/components/shared/types.ts:16`, `FE/components/GroupsView.tsx` (:84-150, ~:476-495, ~:975-1030), `FE/components/ResourceGroupsView.tsx` (:54-68, :267-338), `FE/i18n.ts` (de and en)
- Test: `FE/components/ServerList.test.tsx`, `FE/components/GroupsView.test.tsx`, `FE/components/ResourceGroupsView.test.tsx`

**Interfaces:**
- Consumes: Task 3/4 routes and JSON names (`roles`, `can_manage_storage_servers`, `storage-provisions`).
- Produces:
  - `ServerList` prop `section: 'ai' | 'storage'` (default `'ai'`). `'storage'` loads `listStorageServers`, hides the Applications and Benchmark actions for servers without the `ai` role, and keeps Agent token, Performance, Availability, Hardware, Resource groups.
  - Create form: role checkboxes (KI-Server / Storage-Server), preset from `section`, at least one required. Edit: a "Rollen" control calling `setServerRoles`, showing the 409/403 messages inline.
  - View `storageServers`: `href: '/storage-servers'`, label `Storage-Server` / `Storage servers`, gate: same as `servers`.
  - Groups: perm flag `storageServers` → `can_manage_storage_servers`, label `Storage-Server verwalten` / `Manage storage servers`; `DEFAULT_MANAGER_PERMS.can_manage_storage_servers = false`.
  - Resource groups: a second provision list "Storage-Zugriff" / "Storage access" beside the routing list, with the same candidate picker.

- [ ] **Step 1:** Write tests: `ServerList` in storage section lists from `listStorageServers` and shows no Applications action for a storage-only row; create form sends `roles: ['storage']` from the storage section; role edit shows the conflict message on 409; GroupsView renders and toggles the storage flag (default unchecked on promote); ResourceGroupsView loads and saves storage provisions separately from routing provisions; the storage view is in the nav.
- [ ] **Step 2:** Run `cd gateway/frontend && npx vitest run src/components/ServerList.test.tsx src/components/GroupsView.test.tsx src/components/ResourceGroupsView.test.tsx` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run the Step 2 command, then `npm test`, `npm run build`, `npm run lint`, `npm run format:check` — expect PASS.
- [ ] **Step 5:** Commit `feat(portal-ui): storage-server section, server roles, storage access`.

### Task 6: Agent — directory settings, disk collector, `disks` in the sample

**Files:**
- Create: `SA/collector/disk.go`, `SA/collector/disk_test.go`
- Modify: `SA/config/config.go` (`Config` :123, `fileConfig` :477-524, `Load` :623-670, `Validate` :1240), `SA/config/config_test.go`, `server-agent/testdata/server-agent.config.jsonc`, `server-agent/README.md` (table :43-86), `gateway/backend/internal/gateway/agent_binaries.go` (`buildAgentConfigJSON` :401), `gateway/frontend/src/components/AgentTokenSection.tsx` (`buildServerAgentConfig` :77), `SA/sample/sample.go` (`Sample` :18-102), `SA/sample/sample_test.go`, `SA/agent/agent.go` (`Deps` :1139, `NewFromDeps` :1221, `collectOnce` :2799, `Version` :543 + bump paragraph), `SA/agent/features.go` (:46-459, constants ~:499), `SA/agent/features_test.go` (literals :618, :642, :699, :728, :761), `server-agent/main.go` (:85-122, startup log :586-596)

**Interfaces:**
- Produces:
  - `Config.StorageBinariesDir, StorageModelsDir, InstallBinariesDir, InstallModelsDir string`; file keys and env names per Global Constraints, via `resolveTrimmed`; `Validate` rejects a non-absolute value naming the setting.
  - `type DiskDir struct { Kind, Path string }` and `func (c Config) DiskDirs() []DiskDir` (configured ones only, kinds per Global Constraints).
  - `sample.Disk { Volume string `json:"volume"`; Dirs []string `json:"dirs"`; TotalBytes uint64 `json:"total_bytes"`; FreeBytes uint64 `json:"free_bytes"`; ReadBytes *uint64 `json:"read_bytes,omitempty"`; WriteBytes *uint64 `json:"write_bytes,omitempty"` }`; `Sample.Disks []Disk `json:"disks,omitempty"``. Read/write are cumulative byte counters of the volume's device (the portal derives rates, as for `net`).
  - `type DiskCollector interface { Collect(ctx context.Context, dirs []DiskDir) []sample.Disk }` and `func NewDiskCollector() DiskCollector` — gopsutil `disk.Usage` per dir (free = available to the unprivileged agent); volume = the longest matching mount point from `disk.Partitions(false)` (cached, refreshed every 5 min); counters from `disk.IOCounters` keyed by the partition device's base name (Windows: drive letter), nil when not found; dirs on one volume merged into one entry; a failing dir is skipped (logged once per error change).
  - `Deps.Disks collector.DiskCollector`; `collectOnce` sets `s.Disks` when `DiskDirs()` is non-empty, within `collectTimeout`.
  - Feature `FeatureDiskTelemetry = "disk_telemetry"`, `Since: "0.28.0"`; `Version = "0.28.0"`.

- [ ] **Step 1:** Write config tests `TestLoadStorageAndInstallDirs` (file, env, absent → empty) and `TestValidateRejectsRelativeStorageDir`; add the four keys to the golden, README, `buildAgentConfigJSON` and `buildServerAgentConfig` so the three drift guards stay green.
- [ ] **Step 2:** Write collector tests with an injected usage/partition/iocounter source: `TestDiskCollectorMergesDirsOnOneVolume`, `TestDiskCollectorSkipsFailingDir` (one dir errors → the other reported, no panic), `TestDiskCollectorCountersAbsentWhenDeviceUnknown`; plus `TestDiskCollectorReal` against `t.TempDir()` (total > 0, free ≤ total).
- [ ] **Step 3:** Write `TestSampleDisksOmittedWhenNone` / `TestSampleDisksWireShape` (field names exactly as above, no `null`), extend `TestSampleMarshalMatchesWireContract`'s mirror structs, and an agent test that `collectOnce` attaches disks only when dirs are configured; `TestFeaturesDeclareDiskTelemetry`.
- [ ] **Step 4:** Run `cd server-agent && go test ./internal/config/ ./internal/collector/ ./internal/sample/ ./internal/agent/` and `cd gateway/backend && go test ./internal/gateway/ -run AgentConfig` — expect FAIL.
- [ ] **Step 5:** Implement; bump `Version` with its history paragraph; move the five literals.
- [ ] **Step 6:** Run the Step 4 commands, `GOOS=windows go vet ./...` and `GOOS=darwin go vet ./...` in `server-agent`, and the frontend `AgentTokenSection.test.tsx` — expect PASS.
- [ ] **Step 7:** Commit `feat(agent): storage/install directory settings and disk telemetry (0.28.0)`.

### Task 7: Gateway — ingest, persist and draw disk telemetry

**Files:**
- Modify: `BE/gateway/agent_ingest.go` (`agentTelemetryRequest` :44-132, `telemetrySampleFromRequest` :2863), `BE/routing/store.go` (`TelemetrySample` :655), `BE/store/migrate.go` (migration 127), `BE/store/sqlite_telemetry_samples.go` (:20, :69, scan), `BE/routing/memory_store.go` (:745, :785), `BE/gateway/perf_endpoints.go` (`perfPointDTO` :66, `perfPointFromSample` :111), `FE/api/servers.ts` (`PerfPoint` :365-385), `FE/components/PerformanceSection.tsx`, `FE/i18n.ts`
- Test: `BE/gateway/agent_ingest_disks_test.go`, `BE/store/conformance_test.go`, `BE/gateway/perf_endpoints_test.go`, `FE/components/PerformanceSection.test.tsx`

**Interfaces:**
- Consumes: Task 6 wire shape.
- Produces:
  - `routing.DiskSample { Volume string `json:"volume"`; Dirs []string `json:"dirs"`; TotalBytes uint64 `json:"total_bytes"`; FreeBytes uint64 `json:"free_bytes"`; ReadBytes *uint64 `json:"read_bytes,omitempty"`; WriteBytes *uint64 `json:"write_bytes,omitempty"` }`, `TelemetrySample.Disks []DiskSample`.
  - Ingest validation: drop entries with `free > total`, `total == 0`, no known dir kind, or an empty volume; keep at most 16 entries; unknown dir kinds are removed from `Dirs`.
  - Migration 127 `server_telemetry_samples_disks`: `disks_json text not null default '[]'`.
  - `perfPointDTO.Disks []perfDiskDTO` (`json:"disks"`, same field names); `PerfPoint.disks`.
  - `PerformanceSection`: a "Speicher" panel when any point has disks — per volume a free/total line (with the dir kinds as labels: `Binaries (Storage)`, `Modelle (Storage)`, `Binaries (Installation)`, `Modelle (Installation)`) and a read/write rate chart computed from the counters like `netRateSeries` (:120).

- [ ] **Step 1:** Write `TestIngestStoresDisks`, `TestIngestDropsImplausibleDiskEntries` (free > total, total 0, unknown-only kinds, 17th entry), `TestIngestWithoutDisksStoresEmpty`; conformance `TestConformanceTelemetrySamplesDisks` (round trip on every driver); `TestPerfPointCarriesDisks`; frontend test that the panel appears only with disk data and labels the kinds.
- [ ] **Step 2:** Run `cd gateway/backend && go test ./internal/gateway/ ./internal/store/ -run 'Disks|PerfPoint'` and the PerformanceSection vitest — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run the Step 2 commands (Postgres DSN set), then the full backend `go test ./...`, golangci-lint per module, and the frontend `npm test`, `build`, `lint`, `format:check` — expect PASS.
- [ ] **Step 5:** Commit `feat(gateway): ingest, store and show disk telemetry`.

### Task 8: Architecture documentation

**Files:**
- Create: `docs/architecture/cross-cutting/storage-servers.md` (roles, rights, storage-access provisions, disk telemetry; sections for the later phases marked as planned only where needed for coherence — no promises of behaviour that is not built)
- Modify: `docs/architecture/README.md` (link), `docs/architecture/09-architecture-decisions.md` (ADR-131 server roles and the per-role infrastructure rule; ADR-132 storage-access provisions separate from routing), `docs/architecture/cross-cutting/security-auth-rbac.md` (§12 flowchart and resource table: storage-server row, infra rule), `docs/architecture/reference/data-model.md` (`ai_servers.roles`, manager flag, new table, `disks_json`, migrations 126/127 and the heading `## 4. Migration history (127 migrations)` **with every link to its anchor updated**), `docs/architecture/reference/api-surface.md` + `openapi.yaml` (new routes, `roles`, `can_manage_storage_servers`, `disks`), `docs/architecture/reference/config-env.md` (four agent keys), `docs/architecture/cross-cutting/configuration.md`, `docs/architecture/cross-cutting/telemetry-usage-observability.md` (disks), `docs/architecture/cross-cutting/agent-runtime-manager.md` §7 feature list (`disk_telemetry`) and §7.1 version, `docs/architecture/12-glossary.md` (Storage-Server, server role)

- [ ] **Step 1:** Write the docs.
- [ ] **Step 2:** Run `make lint-docs` (or `scripts/check-docs.sh`) — expect PASS (anchors, index, openapi).
- [ ] **Step 3:** Commit `docs: storage-server roles, rights, storage access and disk telemetry`.

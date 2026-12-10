// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"sort"
	"sync"
	"time"
)

var _ Store = (*MemoryStore)(nil)

type agentTokenRecord struct {
	token      AgentToken
	secretHash string
}

type MemoryStore struct {
	mu           sync.RWMutex
	servers      map[string]AIServer
	telemetry    map[string]ServerTelemetry
	hardware     map[string]ServerHardware
	samples      map[string][]TelemetrySample          // per-server, append-ordered by insert
	availSamples map[string][]ServerAvailabilitySample // per-server, append-ordered
	benchmarks   map[string][]BenchmarkRun             // per-mapping, append-ordered by insert
	affinities   map[AffinityKey]RouteAffinity
	owners       map[string]map[string]struct{}
	// serverAdminGroups mirrors server_admin_groups (admin-group permissions
	// Phase B, migration v50): serverID -> groupID -> the time it was linked
	// (used only for a stable, insertion-ordered listing — mirrors the SQL
	// `order by created_at, group_id`), so a re-link is a natural upsert
	// (first-seen time kept, matching the SQL on-conflict-do-nothing).
	serverAdminGroups map[string]map[string]time.Time
	applications      map[string]Application
	mappings          map[string]ModelMapping
	agentTokens       map[string]agentTokenRecord
	groups            map[string]ModelGroup
	groupMembers      map[string][]GroupMember
	modelSettings     map[string]ModelSetting
	// services / serviceDelegates / serviceAllowed mirror the sqlite
	// services/service_delegates/service_allowed_models tables (Phase 1 service
	// accounts). serviceDelegates maps serviceID -> userID -> canManageSettings;
	// serviceAllowed maps serviceID -> a set of allowed gateway model names.
	services         map[string]Service
	serviceDelegates map[string]map[string]bool
	serviceAllowed   map[string]map[string]struct{}
	// serviceAdminGroups mirrors service_admin_groups (admin-group permissions
	// Phase C, migration v52): serviceID -> groupID -> the time it was linked
	// (used only for a stable, insertion-ordered listing — mirrors the SQL
	// `order by created_at, group_id`), so a re-link is a natural upsert
	// (first-seen time kept, matching the SQL on-conflict-do-nothing).
	// Mirrors serverAdminGroups above.
	serviceAdminGroups map[string]map[string]time.Time
	// resourceGroups / resourceGroupAdminGroups / resourceGroupServers mirror
	// the sqlite resource_groups/resource_group_admin_groups/
	// resource_group_servers tables (Resource Groups Phase 1, migration
	// v54). resourceGroupAdminGroups maps resourceGroupID -> groupID -> the
	// time it was linked (mirrors serviceAdminGroups: which admin groups may
	// MANAGE the resource group); resourceGroupServers maps
	// resourceGroupID -> serverID -> the time it was linked (a DISTINCT
	// relationship — which AI-servers are MEMBERS of the resource group).
	// Both use the same first-seen-time-kept upsert semantics as
	// serverAdminGroups/serviceAdminGroups (mirrors the SQL
	// on-conflict-do-nothing + `order by created_at, <id>`).
	resourceGroups           map[string]ResourceGroup
	resourceGroupAdminGroups map[string]map[string]time.Time
	resourceGroupServers     map[string]map[string]time.Time
	// resourceGroupVendorAccounts mirrors resource_group_vendor_accounts
	// (shared vendor accounts via resource groups, migration v92):
	// resourceGroupID -> vendorAccountID -> the time it was linked. Keyed in the
	// SAME direction as resourceGroupServers (group -> member), not the
	// account-first direction of vendorAccountAdminGroups -- so
	// ResourceGroupsByVendorAccount and the DeleteVendorAccount cascade both scan
	// every group, and DeleteResourceGroup is the single-key delete. Same
	// first-seen-time-kept upsert semantics as the maps above.
	resourceGroupVendorAccounts map[string]map[string]time.Time
	// resourceGroupProvisions mirrors resource_group_provisions (Resource
	// Groups Phase 2 provisioning, migration v55): resourceGroupID -> the set
	// of (target_kind, target_id) pairs it is "provisioned for". Unlike
	// resourceGroupAdminGroups/resourceGroupServers above (ordered by
	// first-seen time to mirror `order by created_at, <id>`),
	// ResourceGroupProvisions is ordered by (kind, target_id) directly
	// (mirrors the SQL `order by target_kind, target_id`), so a plain set —
	// keyed by the (comparable, two-string-field) ResourceGroupProvision
	// value itself — suffices; no per-link timestamp is needed.
	resourceGroupProvisions map[string]map[ResourceGroupProvision]struct{}
	// resourceGroupStorageProvisions mirrors resource_group_storage_provisions
	// (migration 126): the same shape as resourceGroupProvisions, a separate
	// set that never grants routing.
	resourceGroupStorageProvisions map[string]map[ResourceGroupProvision]struct{}
	// storagePackages, storageJobs and transferCaps mirror storage_packages
	// (+ storage_package_files), storage_jobs and server_transfer_capabilities
	// (migration 128).
	storagePackages map[string]StoragePackage
	storageJobs     map[string]StorageJob
	transferCaps    map[string]TransferCapabilities
	// installedPackages mirrors server_installed_packages (migrations 129, 132):
	// serverID -> install job id -> row.
	installedPackages map[string]map[string]InstalledPackage
	// mirrorSources, mirrorProfiles (+ their sources and prefill entries),
	// storageMirror (+ served sources), mirrorIdentities, mirrorPrefillRuns
	// (+ results and fills) and mirrorCacheDeletes mirror the storage-mirror
	// tables of migration 133.
	mirrorSources      map[string]MirrorSource
	mirrorProfiles     map[string]MirrorProfile
	storageMirror      map[string]StorageMirrorSettings
	mirrorIdentities   map[mirrorIdentityKey]MirrorIdentity
	mirrorPrefillRuns  map[string]MirrorPrefillRun
	mirrorCacheDeletes map[string]MirrorCacheDelete
	// principalLimits mirrors principal_limits: principalType -> principalID ->
	// LimitConfig (Phase 2 of the service-accounts work).
	principalLimits map[string]map[string]LimitConfig
	// certificates mirrors the sqlite certificates table (migration v57): domain
	// -> its Certificate row. Certificate has no slice/pointer fields, so a
	// plain value-map assignment is a full copy — no copyCertificate helper
	// needed (mirrors e.g. ResourceGroup's by-value storage).
	certificates map[string]Certificate
	// runtimeSpecs mirrors agent_runtime_specs (migration 65, T1): spec id ->
	// its RuntimeSpec row. RuntimeSpec has no slice/pointer fields, so a plain
	// value-map assignment is a full copy (mirrors certificates above).
	// mapping_id is a unique key on the SQL side, NOT the map key here (id is
	// the primary key there too) — UpsertRuntimeSpec enforces the "1 spec per
	// mapping" invariant by hand, scanning for an existing entry with the
	// same MappingID.
	runtimeSpecs map[string]RuntimeSpec
	// runtimeSpecGPUs mirrors agent_runtime_spec_gpus: spec id -> its per-GPU
	// VRAM rows (unordered on write; RuntimeSpecGPUs sorts by Position on
	// read, mirroring the SQL `order by position, gpu_index`). Deleting a
	// spec cascades deletion of its entry here (mirrors the table's ON
	// DELETE CASCADE).
	runtimeSpecGPUs map[string][]RuntimeSpecGPU
	// coresidency mirrors agent_coresidency_rules (migration 65, Task 2, plus
	// the verdict column of migration 98): applicationID -> its full set of
	// EXPLICIT co-residency pair rows, each carrying an allow/forbid verdict
	// (a pair with no row is the third, "default" state, resolved by
	// coresidencyMode below). SetCoResidencyRules atomically replaces the
	// whole per-application set (delete-then-insert on the SQL side; a single
	// map assignment here, already atomic under m.mu). Unordered on write;
	// CoResidencyRulesByApplication sorts by (MappingAID, MappingBID) on read,
	// mirroring the SQL `order by mapping_a_id, mapping_b_id` (same pattern as
	// runtimeSpecGPUs above).
	coresidency map[string][]CoResidencyRule
	// coresidencyMode mirrors applications.coresidency_mode (migration 99),
	// keyed by application id. An application with no entry is opt_out, the
	// SQL column's DDL default; an entry exists only after SetCoResidencyMode.
	// It is its own map, not a field of Application, for the same reason the
	// column is not a field of the Go type: no application reader reads it, and
	// an application update must not be able to clobber it. Entries die with
	// their application (deleteApplicationLocked), like the SQL column does.
	coresidencyMode map[string]CoResidencyMode
	// gpuBudgets mirrors ai_server_gpu_budgets (migration 66, Task 3): serverID
	// -> its full set of per-GPU VRAM budgets. SetServerGPUBudgets atomically
	// replaces the whole per-server set (delete-then-insert on the SQL side; a
	// single map assignment here, already atomic under m.mu). Unordered on
	// write; ServerGPUBudgets sorts by (GPUVendor, GPUIndex) on read,
	// mirroring the SQL `order by gpu_vendor, gpu_index` (same pattern as
	// runtimeSpecGPUs/coresidency above).
	gpuBudgets map[string][]ServerGPUBudget
	// serverBinaries mirrors server_binaries (migration 103): serverID -> path
	// -> row. Deleted with the server, like the table's cascading FK.
	serverBinaries map[string]map[string]ServerBinary
	// rpcMemberSpecs mirrors rpc_member_specs (migration 104), rpcMemberSpecGPUs
	// its GPU rows by spec id, clusterMembers rpc_cluster_members by head spec
	// id (unordered; reads sort by position), clusterMemberGPUs
	// rpc_cluster_member_gpus by head spec id and rpcSessions rpc_sessions.
	// The cascades are by hand: a server delete drops its member specs and every
	// membership row naming it, a head spec delete drops its membership.
	rpcMemberSpecs    map[string]RPCMemberSpec
	rpcMemberSpecGPUs map[string][]RPCMemberSpecGPU
	clusterMembers    map[string][]ClusterMember
	clusterMemberGPUs map[string][]ClusterMemberGPU
	rpcSessions       []RPCSession
	// runtimeReports mirrors server_runtime_reports (migration 67, Task 4):
	// the latest file-mode runtime report per server. 1:1, upsert-overwrite —
	// same shape as `hardware` above.
	runtimeReports map[string]ServerRuntimeReport
	// mappingCapabilities mirrors model_mapping_capabilities (migration 78):
	// mappingID -> capability -> its CapabilityRow. The capability is the
	// inner map KEY, which is what makes an upsert a natural replacement (the
	// SQL side's on-conflict-do-update) and the ABSENCE of an entry the way
	// "unknown" is expressed — there is no empty verdict to store. Unordered
	// on write; MappingCapabilities sorts by Capability on read, mirroring the
	// SQL `order by capability` (same pattern as runtimeSpecGPUs/coresidency
	// above). CapabilityRow has no slice/pointer fields, so a plain value-map
	// assignment is a full copy (mirrors certificates above). Deleting a
	// mapping cascades its whole entry (see deleteMappingLocked).
	mappingCapabilities map[string]map[string]CapabilityRow
	// mappingReasoning mirrors model_mapping_reasoning (migration 125):
	// mappingID -> its ReasoningSetting (Levels copied on write and read).
	mappingReasoning map[string]ReasoningSetting
	// mappingCache mirrors model_mapping_cache (migration 94, #251): mappingID
	// -> (cache type, scope key) -> its ModelMappingCacheRow. The composite is
	// the inner map KEY, so an upsert is a natural replacement (the SQL side's
	// on-conflict-do-update). Unordered on write; reads sort by ScopeKey,
	// mirroring the SQL `order by scope_key`. ModelMappingCacheRow has no
	// slice/pointer fields, so a plain value-map assignment is a full copy.
	// Deleting a mapping cascades its whole entry (see deleteMappingLocked), and
	// a changed AppModelName drops it (see invalidateMappingCacheOnRenameLocked).
	mappingCache map[string]map[modelMappingCacheKey]ModelMappingCacheRow
	// vendorAccounts mirrors the vendor_accounts table (per-user external AI
	// vendor accounts, migration 82), keyed by account id. Credentials are
	// stored sealed, exactly as the SQL drivers hold them.
	vendorAccounts map[string]VendorAccount
	// vendorAccountModels mirrors vendor_account_models: account id -> the
	// models that account serves (unordered on write; VendorAccountModels sorts
	// by GatewayModel on read, like the SQL `order by gateway_model`).
	// VendorAccountModel holds no pointers, so a copy is a plain slice copy.
	// Deleting the account drops its whole entry (see DeleteVendorAccount).
	vendorAccountModels map[string][]VendorAccountModel
	// vendorAccountUsage mirrors vendor_account_usage: account id -> the latest
	// rate-limit snapshot scraped from that account's upstream responses (one row
	// per account). VendorAccountUsage holds *time.Time pointers, so a copy must
	// deep-copy them (see copyVendorAccountUsage). Deleting the account drops its
	// entry (see DeleteVendorAccount), mirroring the SQL ON DELETE CASCADE FK.
	vendorAccountUsage map[string]VendorAccountUsage
	// vendorAccountPrices mirrors vendor_account_prices: account id -> its price
	// history in insertion order (VendorAccountPrices sorts by ValidFrom on read).
	// vendorAccountCreditReadings mirrors vendor_account_credit_readings, account
	// id -> readings (sorted on read). Both go with the account (DeleteVendorAccount).
	vendorAccountPrices         map[string][]VendorAccountPrice
	vendorAccountCreditReadings map[string][]VendorCreditReading
	// vendorAccountCostLimits mirrors vendor_account_cost_limits: account id ->
	// scope -> limit.
	vendorAccountCostLimits map[string]map[VendorCostLimitScope]VendorAccountCostLimit
	// vendorAccountAdminGroups mirrors vendor_account_admin_groups (migration
	// v91): accountID -> groupID -> the time it was linked (a stable,
	// insertion-ordered listing; a re-link keeps the first-seen time). Keyed
	// account-first like serverAdminGroups, so DeleteVendorAccount cascades it
	// with one single-key delete.
	vendorAccountAdminGroups map[string]map[string]time.Time
	// vendorGroups mirrors vendor_account_groups (migration 114) and
	// vendorGroupMembers vendor_account_group_members: groupID -> the member
	// account ids in position order (position = index + 1).
	vendorGroups       map[string]VendorAccountGroup
	vendorGroupMembers map[string][]string
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		servers:                        map[string]AIServer{},
		telemetry:                      map[string]ServerTelemetry{},
		hardware:                       map[string]ServerHardware{},
		samples:                        map[string][]TelemetrySample{},
		availSamples:                   map[string][]ServerAvailabilitySample{},
		benchmarks:                     map[string][]BenchmarkRun{},
		affinities:                     map[AffinityKey]RouteAffinity{},
		owners:                         map[string]map[string]struct{}{},
		serverAdminGroups:              map[string]map[string]time.Time{},
		applications:                   map[string]Application{},
		mappings:                       map[string]ModelMapping{},
		agentTokens:                    map[string]agentTokenRecord{},
		groups:                         map[string]ModelGroup{},
		groupMembers:                   map[string][]GroupMember{},
		modelSettings:                  map[string]ModelSetting{},
		services:                       map[string]Service{},
		serviceDelegates:               map[string]map[string]bool{},
		serviceAllowed:                 map[string]map[string]struct{}{},
		serviceAdminGroups:             map[string]map[string]time.Time{},
		resourceGroups:                 map[string]ResourceGroup{},
		resourceGroupAdminGroups:       map[string]map[string]time.Time{},
		resourceGroupServers:           map[string]map[string]time.Time{},
		resourceGroupProvisions:        map[string]map[ResourceGroupProvision]struct{}{},
		resourceGroupStorageProvisions: map[string]map[ResourceGroupProvision]struct{}{},
		storagePackages:                map[string]StoragePackage{},
		storageJobs:                    map[string]StorageJob{},
		transferCaps:                   map[string]TransferCapabilities{},
		installedPackages:              map[string]map[string]InstalledPackage{},
		mirrorSources:                  map[string]MirrorSource{},
		mirrorProfiles:                 map[string]MirrorProfile{},
		storageMirror:                  map[string]StorageMirrorSettings{},
		mirrorIdentities:               map[mirrorIdentityKey]MirrorIdentity{},
		mirrorPrefillRuns:              map[string]MirrorPrefillRun{},
		mirrorCacheDeletes:             map[string]MirrorCacheDelete{},
		principalLimits:                map[string]map[string]LimitConfig{},
		certificates:                   map[string]Certificate{},
		runtimeSpecs:                   map[string]RuntimeSpec{},
		runtimeSpecGPUs:                map[string][]RuntimeSpecGPU{},
		coresidency:                    map[string][]CoResidencyRule{},
		coresidencyMode:                map[string]CoResidencyMode{},
		gpuBudgets:                     map[string][]ServerGPUBudget{},
		serverBinaries:                 map[string]map[string]ServerBinary{},
		rpcMemberSpecs:                 map[string]RPCMemberSpec{},
		rpcMemberSpecGPUs:              map[string][]RPCMemberSpecGPU{},
		clusterMembers:                 map[string][]ClusterMember{},
		clusterMemberGPUs:              map[string][]ClusterMemberGPU{},
		runtimeReports:                 map[string]ServerRuntimeReport{},
		mappingCapabilities:            map[string]map[string]CapabilityRow{},
		mappingReasoning:               map[string]ReasoningSetting{},
		mappingCache:                   map[string]map[modelMappingCacheKey]ModelMappingCacheRow{},
		vendorAccounts:                 map[string]VendorAccount{},
		vendorAccountModels:            map[string][]VendorAccountModel{},
		vendorAccountUsage:             map[string]VendorAccountUsage{},
		vendorAccountPrices:            map[string][]VendorAccountPrice{},
		vendorAccountCreditReadings:    map[string][]VendorCreditReading{},
		vendorAccountCostLimits:        map[string]map[VendorCostLimitScope]VendorAccountCostLimit{},

		resourceGroupVendorAccounts: map[string]map[string]time.Time{},
		vendorAccountAdminGroups:    map[string]map[string]time.Time{},
		vendorGroups:                map[string]VendorAccountGroup{},
		vendorGroupMembers:          map[string][]string{},
	}
}

func (m *MemoryStore) CreateAIServer(_ context.Context, host AIServer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(host.Roles) > 0 {
		if _, err := NormalizeServerRoles(host.Roles); err != nil {
			return err
		}
	}
	if _, ok := m.servers[host.ID]; ok {
		return storeerr.ErrConflict
	}
	m.servers[host.ID] = copyAIServer(host)
	return nil
}

// UpdateAIServer mirrors the SQL full-row update, which leaves netbird_ip to
// the NetBird state writes and lan_interfaces to UpdateServerLANInterfaces.
func (m *MemoryStore) UpdateAIServer(_ context.Context, host AIServer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.servers[host.ID]
	if !ok {
		return storeerr.ErrNotFound
	}
	updated := copyAIServer(host)
	updated.NetbirdIP = stored.NetbirdIP
	updated.LANInterfaces = stored.LANInterfaces
	updated.Roles = append([]string(nil), stored.Roles...)
	updated.GPULegacyVendor, updated.GPUVendorNote = stored.GPULegacyVendor, stored.GPUVendorNote
	m.servers[host.ID] = updated
	return nil
}

// UpdateServerLastSeen mirrors the SQL targeted update: it sets only the
// last-seen and updated times. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServerLastSeen(_ context.Context, id string, lastSeenAt, updatedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	seen := lastSeenAt
	server.LastSeenAt = &seen
	server.UpdatedAt = updatedAt
	m.servers[id] = server
	return nil
}

func (m *MemoryStore) AIServerByID(_ context.Context, id string) (AIServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	host, ok := m.servers[id]
	if !ok {
		return AIServer{}, storeerr.ErrNotFound
	}
	return copyAIServer(host), nil
}

func (m *MemoryStore) AIServers(_ context.Context) ([]AIServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.servers))
	for id := range m.servers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	hosts := make([]AIServer, 0, len(ids))
	for _, id := range ids {
		hosts = append(hosts, copyAIServer(m.servers[id]))
	}
	return hosts, nil
}

// SetServerHealth updates only the derived health_status (and updated_at) of a
// server, mirroring the SQLite targeted update. An unknown id is ErrNotFound.
func (m *MemoryStore) SetServerHealth(_ context.Context, serverID, health string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[serverID]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.HealthStatus = health
	server.UpdatedAt = time.Now().UTC()
	m.servers[serverID] = server
	return nil
}

// UpdateServerNetbirdKey mirrors the SQL targeted UPDATE: it sets only the
// enabled flag + setup-key id + tracking-group id of a server. An unknown id is
// ErrNotFound.
func (m *MemoryStore) UpdateServerNetbirdKey(_ context.Context, id string, enabled bool, setupKeyID, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.NetbirdEnabled = enabled
	server.NetbirdSetupKeyID = setupKeyID
	server.NetbirdGroupID = groupID
	m.servers[id] = server
	return nil
}

// UpdateServerNetbirdLink mirrors the SQL targeted UPDATE: it sets only the
// enabled flag + peer id and RESETS connected to false and the mesh IP to "".
// An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServerNetbirdLink(_ context.Context, id string, enabled bool, peerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.NetbirdEnabled = enabled
	server.NetbirdPeerID = peerID
	server.NetbirdIP = ""
	server.NetbirdConnected = false
	m.servers[id] = server
	return nil
}

// UpdateServerNetbirdState mirrors the SQL targeted UPDATE: it sets only the
// domain, peer id, mesh IP, and connected flag. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServerNetbirdState(_ context.Context, id, domain, peerID, ip string, connected bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.Domain = domain
	server.NetbirdPeerID = peerID
	server.NetbirdIP = ip
	server.NetbirdConnected = connected
	m.servers[id] = server
	return nil
}

// ClearServerNetbirdIP mirrors the SQL targeted UPDATE: it empties only the
// mesh IP. An unknown id is ErrNotFound.
func (m *MemoryStore) ClearServerNetbirdIP(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.NetbirdIP = ""
	m.servers[id] = server
	return nil
}

// UpdateServerLANInterfaces mirrors the SQL targeted UPDATE: it sets only the
// reported interface list. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServerLANInterfaces(_ context.Context, id, interfacesJSON string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.LANInterfaces = interfacesJSON
	m.servers[id] = server
	return nil
}

// UpdateServerRoles mirrors the SQL targeted UPDATE: it sets only the roles
// (normalised, an invalid set is rejected). An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServerRoles(_ context.Context, id string, roles []string) error {
	normalized, err := NormalizeServerRoles(roles)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.Roles = normalized
	m.servers[id] = server
	return nil
}

// UpdateServerNetbirdGroups mirrors the SQL targeted UPDATE: it sets only the
// opaque netbird_group_ids JSON mirror. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServerNetbirdGroups(_ context.Context, id, groupsJSON string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.NetbirdGroupIDs = groupsJSON
	m.servers[id] = server
	return nil
}

// UpdateServerNetbirdPeerManaged mirrors the SQL targeted UPDATE: it sets only the
// netbird_peer_managed provenance flag. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServerNetbirdPeerManaged(_ context.Context, id string, managed bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.NetbirdPeerManaged = managed
	m.servers[id] = server
	return nil
}

// UpdateServerNetbirdPolicyOverride mirrors the SQL targeted UPDATE: it sets only
// the netbird_policy_override opt-in/opt-out override. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServerNetbirdPolicyOverride(_ context.Context, id, override string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.NetbirdPolicyOverride = override
	m.servers[id] = server
	return nil
}

// UpdateServerNetbirdAllowPing mirrors the SQL targeted UPDATE: it sets only the
// netbird_allow_ping per-server ping-allow flag. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServerNetbirdAllowPing(_ context.Context, id string, allow bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.NetbirdAllowPing = allow
	m.servers[id] = server
	return nil
}

// UpdateServerNetbirdPingExclude sets only the netbird_ping_exclude per-server flag.
func (m *MemoryStore) UpdateServerNetbirdPingExclude(_ context.Context, id string, exclude bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.NetbirdPingExclude = exclude
	m.servers[id] = server
	return nil
}

// UpdateServerEnergyConfig sets only the five per-server energy-config fields.
func (m *MemoryStore) UpdateServerEnergyConfig(_ context.Context, id string, estimatedWatts, idleWatts, pricePerKwh, pue float64, priceUnit string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.EstimatedWatts = estimatedWatts
	server.IdleWatts = idleWatts
	server.PricePerKwh = pricePerKwh
	server.Pue = pue
	server.PriceUnit = priceUnit
	m.servers[id] = server
	return nil
}

func (m *MemoryStore) DeleteAIServer(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[id]; !ok {
		return storeerr.ErrNotFound
	}
	// Every table with a `server_id ... references ai_servers(id) on delete
	// cascade` FK must lose its rows here, plus everything that cascades
	// TRANSITIVELY through applications and model_mappings — see
	// deleteApplicationLocked / deleteMappingLocked below, which own the
	// transitive half so DeleteApplication and DeleteMapping get the same
	// cascade. The SQL FK graph (grep `references ai_servers(id)` in
	// store/migrate.go) is the checklist; a per-server map missing from this
	// method leaks a dangling row that no SQL driver ever returns, which the
	// memory-mode dev/e2e driver then serves as if the server still existed.
	m.deleteApplicationsForServerLocked(id)
	delete(m.servers, id)
	delete(m.owners, id)                  // server_owners
	delete(m.agentTokens, id)             // agent_tokens (keyed by ServerID)
	delete(m.serverAdminGroups, id)       // server_admin_groups
	delete(m.telemetry, id)               // server_telemetry
	delete(m.hardware, id)                // server_hardware
	delete(m.samples, id)                 // server_telemetry_samples
	delete(m.availSamples, id)            // server_availability_samples
	delete(m.gpuBudgets, id)              // ai_server_gpu_budgets
	delete(m.serverBinaries, id)          // server_binaries
	m.deleteStorageForServerLocked(id)    // storage_packages, server_transfer_capabilities
	delete(m.installedPackages, id)       // server_installed_packages
	m.deleteMirrorForServerLocked(id)     // storage_mirror_settings/_sources, mirror_identities, mirror_cache_deletes
	m.deleteRPCServerStateLocked(id)      // rpc_member_specs, rpc_cluster_members
	delete(m.runtimeReports, id)          // server_runtime_reports
	m.deleteAffinitiesForServerLocked(id) // route_affinity.server_id
	// resourceGroupServers is keyed resourceGroupID -> serverID (the REVERSE
	// direction from serverAdminGroups' serverID -> groupID), so cascading a
	// server delete needs to drop id from EVERY resource group's server set —
	// mirrors the resource_group_servers FK ON DELETE CASCADE on server_id.
	for _, servers := range m.resourceGroupServers {
		delete(servers, id)
	}
	// certificates.server_id carries a real FK ON DELETE CASCADE (migration
	// v57) -- mirror it by dropping any certificate linked to this server.
	for domain, cert := range m.certificates {
		if cert.ServerID == id {
			delete(m.certificates, domain)
		}
	}
	return nil
}

// deleteAffinitiesForServerLocked drops every route_affinity row pinned to
// serverID. affinities is keyed by AffinityKey (api token + model + flavor +
// session), not by server, so the cascade is a scan over the values — the
// same shape as the certificates loop above. Callers must hold m.mu for
// writing.
func (m *MemoryStore) deleteAffinitiesForServerLocked(serverID string) {
	for key, aff := range m.affinities {
		if aff.ServerID == serverID {
			delete(m.affinities, key)
		}
	}
}

func (m *MemoryStore) SetServerOwners(_ context.Context, serverID string, userIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	set := make(map[string]struct{}, len(userIDs))
	for _, id := range userIDs {
		set[id] = struct{}{}
	}
	m.owners[serverID] = set
	return nil
}

func (m *MemoryStore) ServerOwners(_ context.Context, serverID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.owners[serverID]))
	for id := range m.owners[serverID] {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func (m *MemoryStore) ServersByOwner(_ context.Context, userID string) ([]AIServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0)
	for serverID, set := range m.owners {
		if _, ok := set[userID]; ok {
			if _, exists := m.servers[serverID]; exists {
				ids = append(ids, serverID)
			}
		}
	}
	sort.Strings(ids)
	out := make([]AIServer, 0, len(ids))
	for _, id := range ids {
		out = append(out, copyAIServer(m.servers[id]))
	}
	return out, nil
}

// UpdateServerSystemGroup mirrors the SQL targeted UPDATE: it sets only
// system_group_id. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServerSystemGroup(_ context.Context, serverID, systemGroupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[serverID]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.SystemGroupID = systemGroupID
	m.servers[serverID] = server
	return nil
}

// UpdateServerCertificateOverride sets only the certificate_override field.
func (m *MemoryStore) UpdateServerCertificateOverride(_ context.Context, id, override string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	srv, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	srv.CertificateOverride = override
	m.servers[id] = srv
	return nil
}

// UpdateServerHTTPSSwitchOverride sets only the https_switch_override field
// (P4's per-server https-auto-switch opt-in/opt-out). Mirrors
// UpdateServerCertificateOverride.
func (m *MemoryStore) UpdateServerHTTPSSwitchOverride(_ context.Context, id, override string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	srv, ok := m.servers[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	srv.HTTPSSwitchOverride = override
	m.servers[id] = srv
	return nil
}

// SetServerAdminGroup mirrors the SQL upsert (on-conflict-do-nothing on the
// (server_id, group_id) pair): a re-link keeps the first-seen time. An
// unknown serverID is ErrNotFound (mirrors the FK violation the SQL store
// surfaces); groupID is an opaque string here — routing.MemoryStore holds no
// user_groups data to validate it against (the SQL store's real FK is the
// authority for that check; the memory driver mirrors the server_owners
// cascade's own reach, which likewise cannot validate a foreign user_id).
func (m *MemoryStore) SetServerAdminGroup(_ context.Context, serverID, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[serverID]; !ok {
		return storeerr.ErrNotFound
	}
	groups, ok := m.serverAdminGroups[serverID]
	if !ok {
		groups = map[string]time.Time{}
		m.serverAdminGroups[serverID] = groups
	}
	if _, had := groups[groupID]; !had {
		groups[groupID] = time.Now().UTC()
	}
	return nil
}

// RemoveServerAdminGroup mirrors the SQL delete: a no-op (non-error) when the
// link does not exist.
func (m *MemoryStore) RemoveServerAdminGroup(_ context.Context, serverID, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if groups, ok := m.serverAdminGroups[serverID]; ok {
		delete(groups, groupID)
	}
	return nil
}

// ServerAdminGroups mirrors the SQL `order by created_at, group_id` listing.
// Always non-nil, empty when none.
func (m *MemoryStore) ServerAdminGroups(_ context.Context, serverID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedByFirstSeen(m.serverAdminGroups[serverID]), nil
}

// ServersByAdminGroups mirrors the SQL join+distinct: every server linked to
// ANY of groupIDs, deduped by server id, sorted by id. An empty groupIDs
// returns an empty slice without scanning the map (mirrors the SQL store's
// no-query short-circuit).
func (m *MemoryStore) ServersByAdminGroups(_ context.Context, groupIDs []string) ([]AIServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(groupIDs) == 0 {
		return make([]AIServer, 0), nil
	}
	want := make(map[string]struct{}, len(groupIDs))
	for _, id := range groupIDs {
		want[id] = struct{}{}
	}
	ids := make([]string, 0)
	for serverID, groups := range m.serverAdminGroups {
		if _, exists := m.servers[serverID]; !exists {
			continue
		}
		for groupID := range groups {
			if _, ok := want[groupID]; ok {
				ids = append(ids, serverID)
				break
			}
		}
	}
	sort.Strings(ids)
	out := make([]AIServer, 0, len(ids))
	for _, id := range ids {
		out = append(out, copyAIServer(m.servers[id]))
	}
	return out, nil
}

func (m *MemoryStore) UpsertTelemetry(_ context.Context, telemetry ServerTelemetry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[telemetry.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	m.telemetry[telemetry.ServerID] = telemetry
	return nil
}

func (m *MemoryStore) TelemetryByServer(_ context.Context, serverID string) (ServerTelemetry, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	telemetry, ok := m.telemetry[serverID]
	return telemetry, ok, nil
}

// UpsertServerHardware stores the latest hardware inventory for its server. An
// unknown ServerID classifies as ErrNotFound (mirrors UpsertTelemetry).
func (m *MemoryStore) UpsertServerHardware(_ context.Context, hw ServerHardware) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[hw.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	m.hardware[hw.ServerID] = hw
	return nil
}

// ServerHardwareByServer returns the latest hardware inventory for serverID.
func (m *MemoryStore) ServerHardwareByServer(_ context.Context, serverID string) (ServerHardware, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	hw, ok := m.hardware[serverID]
	return hw, ok, nil
}

// InsertTelemetrySample appends one rich telemetry sample for its server. An
// unknown ServerID classifies as ErrNotFound (mirrors UpsertTelemetry). The
// sample's gpu/net slices are deep-copied on store to avoid caller aliasing.
func (m *MemoryStore) InsertTelemetrySample(_ context.Context, sample TelemetrySample) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[sample.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	m.samples[sample.ServerID] = append(m.samples[sample.ServerID], copyTelemetrySample(sample))
	return nil
}

// TelemetrySamples returns the samples for serverID within [from,to] inclusive,
// ordered ascending by reported_at. When limit > 0 and more rows match, the
// result is decimated to at most limit evenly-spaced points (oldest+newest kept).
// Returned samples are deep copies.
func (m *MemoryStore) TelemetrySamples(_ context.Context, serverID string, from, to time.Time, limit int) ([]TelemetrySample, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	matched := make([]TelemetrySample, 0)
	for _, sample := range m.samples[serverID] {
		if sample.ReportedAt.Before(from) || sample.ReportedAt.After(to) {
			continue
		}
		matched = append(matched, copyTelemetrySample(sample))
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].ReportedAt.Before(matched[j].ReportedAt) })
	return DecimateTelemetrySamples(matched, limit), nil
}

// PruneTelemetrySamples deletes samples older than the cutoff (retention).
func (m *MemoryStore) PruneTelemetrySamples(_ context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for serverID, samples := range m.samples {
		kept := make([]TelemetrySample, 0, len(samples))
		for _, sample := range samples {
			if sample.ReportedAt.Before(before) {
				continue
			}
			kept = append(kept, sample)
		}
		m.samples[serverID] = kept
	}
	return nil
}

// InsertServerAvailabilitySample appends one availability sample for its server.
// An unknown ServerID classifies as ErrNotFound.
func (m *MemoryStore) InsertServerAvailabilitySample(_ context.Context, sample ServerAvailabilitySample) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[sample.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	m.availSamples[sample.ServerID] = append(m.availSamples[sample.ServerID], sample)
	return nil
}

// ServerAvailabilitySamples returns the samples for serverID within [from,to]
// inclusive, ascending, with same-state runs collapsed (see reduce). limit>0 caps.
func (m *MemoryStore) ServerAvailabilitySamples(_ context.Context, serverID string, from, to time.Time, limit int) ([]ServerAvailabilitySample, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	matched := make([]ServerAvailabilitySample, 0)
	for _, sample := range m.availSamples[serverID] {
		if sample.ReportedAt.Before(from) || sample.ReportedAt.After(to) {
			continue
		}
		matched = append(matched, sample)
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].ReportedAt.Before(matched[j].ReportedAt) })
	return ReduceAvailabilitySamples(matched, AvailabilityGapFloor, limit), nil
}

// PruneServerAvailabilitySamples deletes samples older than the cutoff.
func (m *MemoryStore) PruneServerAvailabilitySamples(_ context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for serverID, samples := range m.availSamples {
		kept := make([]ServerAvailabilitySample, 0, len(samples))
		for _, sample := range samples {
			if sample.ReportedAt.Before(before) {
				continue
			}
			kept = append(kept, sample)
		}
		m.availSamples[serverID] = kept
	}
	return nil
}

// InsertBenchmarkRun appends one benchmark-run history row for its mapping. An
// unknown MappingID classifies as ErrNotFound (mirrors the SQL FK cascade). An
// empty run.ID gets a generated one (mirrors the SQLite store so a memory-backed
// dev deployment surfaces the same non-empty ids).
func (m *MemoryStore) InsertBenchmarkRun(_ context.Context, run BenchmarkRun) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mappings[run.MappingID]; !ok {
		return storeerr.ErrNotFound
	}
	if run.ID == "" {
		run.ID = newBenchmarkRunID()
	}
	if run.Kind == "" {
		run.Kind = "speed"
	}
	m.benchmarks[run.MappingID] = append(m.benchmarks[run.MappingID], run)
	return nil
}

func newBenchmarkRunID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "bmk_" + hex.EncodeToString(b[:])
}

// BenchmarkRunsByMapping returns the benchmark-run history for mappingID,
// newest-first (created_at desc). A non-positive limit defaults to 50.
func (m *MemoryStore) BenchmarkRunsByMapping(_ context.Context, mappingID string, limit int) ([]BenchmarkRun, error) {
	if limit <= 0 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	runs := append([]BenchmarkRun(nil), m.benchmarks[mappingID]...)
	sort.Slice(runs, func(i, j int) bool { return runs[i].CreatedAt.After(runs[j].CreatedAt) })
	if len(runs) > limit {
		runs = runs[:limit]
	}
	return runs, nil
}

// PruneBenchmarkRuns deletes benchmark-run rows older than the cutoff (retention).
func (m *MemoryStore) PruneBenchmarkRuns(_ context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for mappingID, runs := range m.benchmarks {
		kept := make([]BenchmarkRun, 0, len(runs))
		for _, run := range runs {
			if run.CreatedAt.Before(before) {
				continue
			}
			kept = append(kept, run)
		}
		m.benchmarks[mappingID] = kept
	}
	return nil
}

func (m *MemoryStore) UpsertAffinity(_ context.Context, affinity RouteAffinity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.affinities[affinityKey(affinity)] = affinity
	return nil
}

func (m *MemoryStore) Affinity(_ context.Context, key AffinityKey) (RouteAffinity, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	affinity, ok := m.affinities[key]
	return affinity, ok, nil
}

func (m *MemoryStore) DeleteAffinity(_ context.Context, key AffinityKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.affinities, key)
	return nil
}

func (m *MemoryStore) CreateApplication(_ context.Context, app Application) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.applications[app.ID]; ok {
		return storeerr.ErrConflict
	}
	if _, ok := m.servers[app.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	if m.applicationPortTakenLocked(app.ServerID, app.Port, "") {
		return storeerr.ErrConflict
	}
	if app.Type == ProviderServerAgent && m.serverAgentApplicationExistsLocked(app.ServerID, "") {
		return storeerr.ErrConflict
	}
	m.applications[app.ID] = copyApplication(app)
	return nil
}

func (m *MemoryStore) UpdateApplication(_ context.Context, app Application) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.applications[app.ID]; !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.servers[app.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	if m.applicationPortTakenLocked(app.ServerID, app.Port, app.ID) {
		return storeerr.ErrConflict
	}
	if app.Type == ProviderServerAgent && m.serverAgentApplicationExistsLocked(app.ServerID, app.ID) {
		return storeerr.ErrConflict
	}
	m.applications[app.ID] = copyApplication(app)
	return nil
}

// serverAgentApplicationExistsLocked reports whether serverID already has a
// ProviderServerAgent application other than excludeID (pass "" on the create
// path, the written application's own id on the update path so an in-place
// edit of the server's own server_agent application is not a self-collision).
//
// This mirrors migration 68's partial unique index on
// applications(server_id) where type = 'server_agent' -- SQL side ->
// ErrConflict, so MemoryStore must reject it the same way. Shape copied from
// applicationPortTakenLocked above, with one deliberate difference: the port
// gate has no SQL constraint behind it at all, while this one does, so a
// memory/SQL divergence here is observable through the API.
//
// This is the BACKSTOP, not the primary gate: portal.Service checks the same
// condition before it writes (returning the honest
// ErrServerAgentApplicationExists sentinel), but that check reads, releases
// the lock and then calls CreateApplication in no transaction, so two
// concurrent creates can both pass it. Catching the loser here is exactly
// this guard's job -- do not read the service-level gate as race-free.
// Callers must hold m.mu for writing.
func (m *MemoryStore) serverAgentApplicationExistsLocked(serverID, excludeID string) bool {
	for id, existing := range m.applications {
		if id == excludeID {
			continue
		}
		if existing.ServerID == serverID && existing.Type == ProviderServerAgent {
			return true
		}
	}
	return false
}

func (m *MemoryStore) applicationPortTakenLocked(serverID string, port int, excludeID string) bool {
	for id, existing := range m.applications {
		if id == excludeID {
			continue
		}
		if existing.ServerID == serverID && existing.Port == port {
			return true
		}
	}
	return false
}

func (m *MemoryStore) ApplicationByID(_ context.Context, id string) (Application, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	app, ok := m.applications[id]
	if !ok {
		return Application{}, storeerr.ErrNotFound
	}
	return copyApplication(app), nil
}

func (m *MemoryStore) ApplicationsByServer(_ context.Context, serverID string) ([]Application, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0)
	for id, app := range m.applications {
		if app.ServerID == serverID {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	apps := make([]Application, 0, len(ids))
	for _, id := range ids {
		apps = append(apps, copyApplication(m.applications[id]))
	}
	return apps, nil
}

func (m *MemoryStore) DeleteApplication(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.applications[id]; !ok {
		return storeerr.ErrNotFound
	}
	m.deleteApplicationLocked(id)
	return nil
}

// deleteApplicationsForServerLocked removes every application owned by
// serverID, with the full cascade. Callers must hold m.mu for writing.
func (m *MemoryStore) deleteApplicationsForServerLocked(serverID string) {
	for id, app := range m.applications {
		if app.ServerID == serverID {
			m.deleteApplicationLocked(id)
		}
	}
}

// deleteApplicationLocked removes one application plus everything the SQL FK
// graph cascades from `applications`: its mappings (and, through
// deleteMappingLocked, everything under them), its co-residency matrix
// (agent_coresidency_rules.application_id) and its route affinities
// (route_affinity.application_id). Callers must hold m.mu for writing.
//
// Sharing this between DeleteApplication and the server-delete path is what
// keeps the two cascades identical; before it existed both stopped at
// `mappings` and left the rest of the per-application state dangling.
func (m *MemoryStore) deleteApplicationLocked(applicationID string) {
	m.deleteMappingsForApplicationLocked(applicationID)
	delete(m.applications, applicationID)
	delete(m.coresidency, applicationID)
	delete(m.coresidencyMode, applicationID)
	for key, aff := range m.affinities {
		if aff.ApplicationID == applicationID {
			delete(m.affinities, key)
		}
	}
}

// deleteMappingsForApplicationLocked removes every mapping owned by
// applicationID, with the full cascade. Callers must hold m.mu for writing.
func (m *MemoryStore) deleteMappingsForApplicationLocked(applicationID string) {
	for id, mapping := range m.mappings {
		if mapping.ApplicationID == applicationID {
			m.deleteMappingLocked(id)
		}
	}
}

// deleteMappingLocked removes one mapping plus everything the SQL FK graph
// cascades from `model_mappings`: its benchmark runs
// (model_mapping_benchmarks.mapping_id), its capability rows
// (model_mapping_capabilities.mapping_id), its reasoning row
// (model_mapping_reasoning.mapping_id), its cache rows
// (model_mapping_cache.mapping_id), its runtime spec
// (agent_runtime_specs.mapping_id) and that spec's per-GPU rows
// (agent_runtime_spec_gpus.spec_id, a second hop), and any co-residency pair
// naming it on EITHER side (agent_coresidency_rules.mapping_a_id /
// mapping_b_id — a partial removal from the owning application's set, unlike
// the whole-set delete in deleteApplicationLocked). Callers must hold m.mu
// for writing.
func (m *MemoryStore) deleteMappingLocked(mappingID string) {
	delete(m.mappings, mappingID)
	delete(m.benchmarks, mappingID)
	delete(m.mappingCapabilities, mappingID)
	delete(m.mappingReasoning, mappingID)
	delete(m.mappingCache, mappingID)
	for specID, spec := range m.runtimeSpecs {
		if spec.MappingID == mappingID {
			delete(m.runtimeSpecs, specID)
			delete(m.runtimeSpecGPUs, specID)
			m.deleteClusterMembersLocked(specID)
		}
	}
	for appID, rules := range m.coresidency {
		kept := make([]CoResidencyRule, 0, len(rules))
		for _, r := range rules {
			if r.MappingAID == mappingID || r.MappingBID == mappingID {
				continue
			}
			kept = append(kept, r)
		}
		if len(kept) != len(rules) {
			m.coresidency[appID] = kept
		}
	}
}

func (m *MemoryStore) CreateMapping(_ context.Context, mapping ModelMapping) error {
	if err := ValidateMappingAudioMetrics(mapping); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mappings[mapping.ID]; ok {
		return storeerr.ErrConflict
	}
	if _, ok := m.applications[mapping.ApplicationID]; !ok {
		return storeerr.ErrNotFound
	}
	m.mappings[mapping.ID] = mapping
	return nil
}

func (m *MemoryStore) UpdateMapping(_ context.Context, mapping ModelMapping) error {
	if err := ValidateMappingAudioMetrics(mapping); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.mappings[mapping.ID]
	if !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.applications[mapping.ApplicationID]; !ok {
		return storeerr.ErrNotFound
	}
	m.invalidateMappingCacheOnRenameLocked(stored, mapping.AppModelName)
	m.mappings[mapping.ID] = mapping
	return nil
}

// invalidateMappingCacheOnRenameLocked drops a mapping's cache rows when the
// incoming app_model_name differs from the stored one, mirroring the SQL
// writers' same-transaction delete (see SQLStore.deleteMappingCacheIfRenamed).
// It runs only after every refusal check has passed, so a rejected update
// invalidates nothing -- the in-memory equivalent of the SQL rollback. Callers
// must hold m.mu for writing.
func (m *MemoryStore) invalidateMappingCacheOnRenameLocked(stored ModelMapping, incomingAppModelName string) {
	if stored.AppModelName != incomingAppModelName {
		delete(m.mappingCache, stored.ID)
	}
}

// UpdateMappingEditable mirrors the SQLite CASE-per-column writer: it starts
// from the STORED row (so unsupplied metric columns keep their probed values),
// overlays the operator-editable columns, and overlays only the metric columns
// the mask marks supplied plus the provenance stamp when any is (issue #65).
func (m *MemoryStore) UpdateMappingEditable(_ context.Context, mapping ModelMapping, metrics MappingMetricsMask) error {
	if metrics.AnyAudio() {
		if err := ValidateMappingAudioMetrics(mapping); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.mappings[mapping.ID]
	if !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.applications[mapping.ApplicationID]; !ok {
		return storeerr.ErrNotFound
	}
	m.invalidateMappingCacheOnRenameLocked(existing, mapping.AppModelName)
	existing.ApplicationID = mapping.ApplicationID
	existing.GatewayModelName = mapping.GatewayModelName
	existing.AppModelName = mapping.AppModelName
	existing.Status = mapping.Status
	existing.MetricsLocked = mapping.MetricsLocked
	existing.UpdatedAt = mapping.UpdatedAt
	if metrics.GenTokensPerSecond {
		existing.GenTokensPerSecond = mapping.GenTokensPerSecond
	}
	if metrics.PromptTokensPerSecond {
		existing.PromptTokensPerSecond = mapping.PromptTokensPerSecond
	}
	if metrics.LoadTimeMS {
		existing.LoadTimeMS = mapping.LoadTimeMS
	}
	if metrics.ContextSize {
		existing.ContextSize = mapping.ContextSize
	}
	if metrics.EnergyWhPerToken {
		existing.EnergyWhPerToken = mapping.EnergyWhPerToken
	}
	if metrics.MaxConcurrency {
		existing.MaxConcurrency = mapping.MaxConcurrency
	}
	if metrics.RecommendedConcurrency {
		existing.RecommendedConcurrency = mapping.RecommendedConcurrency
	}
	if metrics.GenTokensPerSecondAtCapacity {
		existing.GenTokensPerSecondAtCapacity = mapping.GenTokensPerSecondAtCapacity
	}
	if metrics.AudioRateX {
		existing.AudioRateX = mapping.AudioRateX
	}
	if metrics.AudioTTFAMS {
		existing.AudioTTFAMS = mapping.AudioTTFAMS
	}
	if metrics.AudioConcurrencyPair {
		existing.AudioRealtimeConcurrency = mapping.AudioRealtimeConcurrency
		existing.AudioConcurrencyLimit = mapping.AudioConcurrencyLimit
	}
	if metrics.AnyAudio() && mapping.AudioMetricsUpdatedAt != nil {
		existing.AudioMetricsUpdatedAt = mapping.AudioMetricsUpdatedAt
	}
	if metrics.Any() {
		existing.MetricsSource = mapping.MetricsSource
		// Mirror the SQL COALESCE(?, metrics_updated_at): a nil stamp keeps the
		// stored one rather than nulling it, so the two stores never diverge on
		// the (caller-unreachable) supply-a-metric-with-no-stamp corner.
		if mapping.MetricsUpdatedAt != nil {
			existing.MetricsUpdatedAt = mapping.MetricsUpdatedAt
		}
	}
	m.mappings[mapping.ID] = existing
	return nil
}

// UpdateMappingContextProbe sets a mapping's context_size + provenance from a
// context probe, only while it is unlocked. A missing or locked mapping is a
// benign no-op (mirrors the SQL metrics_locked = 0 guard).
func (m *MemoryStore) UpdateMappingContextProbe(_ context.Context, id string, contextSize int, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mapping, ok := m.mappings[id]
	if !ok || mapping.MetricsLocked {
		return nil
	}
	mapping.ContextSize = contextSize
	mapping.MetricsSource = "probe"
	t := at
	mapping.MetricsUpdatedAt = &t
	m.mappings[id] = mapping
	return nil
}

// MappingCapabilities lists one mapping's capability rows ordered by
// capability (mirroring the SQL `order by capability`; the map is unordered
// on write, same pattern as runtimeSpecGPUs/coresidency). A mapping with no
// rows yields an empty, non-nil slice.
func (m *MemoryStore) MappingCapabilities(_ context.Context, mappingID string) ([]CapabilityRow, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.mappingCapabilitiesLocked(mappingID), nil
}

// mappingCapabilitiesLocked is MappingCapabilities' body, so the bulk reader
// can reuse it under one lock. Callers must hold m.mu.
func (m *MemoryStore) mappingCapabilitiesLocked(mappingID string) []CapabilityRow {
	stored := m.mappingCapabilities[mappingID]
	out := make([]CapabilityRow, 0, len(stored))
	for _, row := range stored {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Capability < out[j].Capability })
	return out
}

// MappingCapabilitiesForMappings mirrors the SQL bulk reader: a mapping with
// no rows contributes NO key (not an empty slice), so a caller's zero-value
// lookup means "every capability unknown" on both drivers alike.
func (m *MemoryStore) MappingCapabilitiesForMappings(_ context.Context, mappingIDs []string) (map[string][]CapabilityRow, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string][]CapabilityRow, len(mappingIDs))
	for _, id := range mappingIDs {
		if len(m.mappingCapabilities[id]) == 0 {
			continue
		}
		out[id] = m.mappingCapabilitiesLocked(id)
	}
	return out, nil
}

// UpsertMappingCapabilities writes rows, replacing any row for the same
// (mapping, capability) — the map key is the capability, matching the SQL
// on-conflict-do-update. It mirrors that upsert's precedence BACKSTOP (issue
// #79): a lower-rank source may not overwrite a higher-rank stored row, so a
// rank-3 manual verdict is not clobbered by a probe that raced the caller's
// check; equal ranks still write. WritableCapabilityRows stays the primary
// check and the only one that skips an unchanged write. Unlike every metric
// writer here it carries no metrics_locked guard: see the Store interface's
// own UpsertMappingCapabilities doc for the full argument, which is what this
// table has instead of the lock the pre-78 capability columns had to argue
// their way out of.
//
// Every row is validated (ValidateCapabilityRow) before anything is written
// — the same check SQLiteStore's UpsertMappingCapabilities makes, so the two
// drivers cannot diverge on what counts as a valid row.
//
// mappingID must reference an existing mapping — a hand-rolled FK existence
// check against m.mappings, mirroring UpsertRuntimeSpec/InsertBenchmarkRun's
// own checks above for the same reason: both SQL drivers reject this insert
// with a real foreign-key violation (SQLite runs with referential integrity
// on), so silently fabricating a mapping_capabilities entry for a mapping
// that does not exist — the ORIGINAL behavior here — was a driver
// divergence, not a deliberate design choice. It is reachable only via a
// TOCTOU (the mapping deleted between a caller's resolve step and this
// write); every current caller is best-effort, so the error surfaces as one
// log line and never rejects the request or sample that triggered it. A
// zero-length rows is still a true no-op regardless — checked first, before
// the existence check, so it costs nothing and cannot fail on a mapping this
// caller never intended to touch.
func (m *MemoryStore) UpsertMappingCapabilities(_ context.Context, mappingID string, rows []CapabilityRow) error {
	for _, r := range rows {
		if err := ValidateCapabilityRow(r); err != nil {
			return err
		}
	}
	if len(rows) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mappings[mappingID]; !ok {
		return storeerr.ErrNotFound
	}
	byCapability := m.mappingCapabilities[mappingID]
	if byCapability == nil {
		byCapability = map[string]CapabilityRow{}
		m.mappingCapabilities[mappingID] = byCapability
	}
	for _, row := range rows {
		// Mirror the SQL upsert's precedence guard (issue #79): a lower-rank
		// source may not overwrite a higher-rank one, even if a check-then-act
		// caller decided it could before a rank-3 manual verdict landed in
		// between. Equal ranks still write (a newer probe replacing an older
		// one, an operator restating a manual), matching the SQL `>=`.
		if existing, ok := byCapability[row.Capability]; ok &&
			capabilitySourceRank(row.Source) < capabilitySourceRank(existing.Source) {
			continue
		}
		byCapability[row.Capability] = row
	}
	return nil
}

// DeleteMappingCapability returns one capability to UNKNOWN. Deleting a row
// that is not there is a benign no-op, mirroring the SQL delete's 0 rows
// affected.
func (m *MemoryStore) DeleteMappingCapability(_ context.Context, mappingID, capability string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	byCapability := m.mappingCapabilities[mappingID]
	delete(byCapability, capability)
	if len(byCapability) == 0 {
		delete(m.mappingCapabilities, mappingID)
	}
	return nil
}

// modelMappingCacheKey is the part of model_mapping_cache's composite primary
// key that follows the mapping id: MemoryStore keys the inner map by it so an
// upsert replaces in place, exactly as the SQL on-conflict-do-update does.
type modelMappingCacheKey struct {
	cacheType string
	scopeKey  string
}

// UpsertModelMappingCache writes one cache row, replacing any row for the same
// (mapping, cache type, scope key). It validates the row first
// (ValidateModelMappingCacheRow, the same check the SQL drivers make) and then
// requires the mapping to exist -- a hand-rolled FK existence check mirroring
// UpsertMappingCapabilities, because the SQL drivers reject an orphan row with
// a real foreign-key violation and silently fabricating one here would be a
// driver divergence.
func (m *MemoryStore) UpsertModelMappingCache(_ context.Context, row ModelMappingCacheRow) error {
	if err := ValidateModelMappingCacheRow(row); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mappings[row.MappingID]; !ok {
		return storeerr.ErrNotFound
	}
	byKey := m.mappingCache[row.MappingID]
	if byKey == nil {
		byKey = map[modelMappingCacheKey]ModelMappingCacheRow{}
		m.mappingCache[row.MappingID] = byKey
	}
	byKey[modelMappingCacheKey{cacheType: row.CacheType, scopeKey: row.ScopeKey}] = row
	return nil
}

// ModelMappingCache lists one mapping's cache rows of one cache type ordered
// by scope key (mirroring the SQL `order by scope_key`; the map is unordered
// on write). A mapping with no such rows yields an empty, non-nil slice.
func (m *MemoryStore) ModelMappingCache(_ context.Context, mappingID, cacheType string) ([]ModelMappingCacheRow, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.modelMappingCacheLocked(mappingID, cacheType), nil
}

// modelMappingCacheLocked is ModelMappingCache's body, so the bulk reader can
// reuse it under one lock. Callers must hold m.mu.
func (m *MemoryStore) modelMappingCacheLocked(mappingID, cacheType string) []ModelMappingCacheRow {
	stored := m.mappingCache[mappingID]
	out := make([]ModelMappingCacheRow, 0, len(stored))
	for key, row := range stored {
		if key.cacheType == cacheType {
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ScopeKey < out[j].ScopeKey })
	return out
}

// ModelMappingCacheForMappings mirrors the SQL bulk reader: a mapping with no
// rows of the type contributes NO key (not an empty slice), and a repeated id
// is read once because the result is assigned per id.
func (m *MemoryStore) ModelMappingCacheForMappings(_ context.Context, mappingIDs []string, cacheType string) (map[string][]ModelMappingCacheRow, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string][]ModelMappingCacheRow, len(mappingIDs))
	for _, id := range mappingIDs {
		if rows := m.modelMappingCacheLocked(id, cacheType); len(rows) > 0 {
			out[id] = rows
		}
	}
	return out, nil
}

// DeleteModelMappingCache removes every cache row of one mapping. Deleting
// where there is nothing is a benign no-op, mirroring the SQL delete's 0 rows
// affected.
func (m *MemoryStore) DeleteModelMappingCache(_ context.Context, mappingID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.mappingCache, mappingID)
	return nil
}

// UpdateMappingBenchmarkMetrics sets a mapping's measured throughput + load time +
// provenance from a benchmark run, only while it is unlocked. A run writes only
// what it measured: a value of 0 or below means not measured and keeps the stored
// column. A call that measured nothing writes nothing, provenance included. A
// missing or locked mapping is a benign no-op (mirrors the SQL metrics_locked = 0
// guard).
func (m *MemoryStore) UpdateMappingBenchmarkMetrics(_ context.Context, id string, genTPS, promptTPS float64, loadMS int, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mapping, ok := m.mappings[id]
	if !ok || mapping.MetricsLocked {
		return nil
	}
	if genTPS <= 0 && promptTPS <= 0 && loadMS <= 0 {
		return nil
	}
	if genTPS > 0 {
		mapping.GenTokensPerSecond = genTPS
	}
	if promptTPS > 0 {
		mapping.PromptTokensPerSecond = promptTPS
	}
	if loadMS > 0 {
		mapping.LoadTimeMS = loadMS
	}
	mapping.MetricsSource = "benchmark"
	t := at
	mapping.MetricsUpdatedAt = &t
	m.mappings[id] = mapping
	return nil
}

// ewma blends a live sample into an existing value: a non-positive sample leaves
// the value unchanged, a stored non-positive value is seeded directly by the first
// positive sample, and otherwise the result is alpha*sample + (1-alpha)*old.
// Mirrors the 3-branch SQL CASE in SQLiteStore.UpdateMappingOpportunisticMetrics.
func ewma(old, sample, alpha float64) float64 {
	switch {
	case sample <= 0:
		return old
	case old <= 0:
		return sample
	default:
		return alpha*sample + (1-alpha)*old
	}
}

// UpdateMappingOpportunisticMetrics EWMA-updates gen/prompt throughput from a live
// usage sample, only while the mapping is unlocked. A missing or locked mapping is a
// benign no-op (mirrors the SQL metrics_locked = 0 guard).
func (m *MemoryStore) UpdateMappingOpportunisticMetrics(_ context.Context, id string, genSample, promptSample, alpha float64, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mapping, ok := m.mappings[id]
	if !ok || mapping.MetricsLocked {
		return nil
	}
	mapping.GenTokensPerSecond = ewma(mapping.GenTokensPerSecond, genSample, alpha)
	mapping.PromptTokensPerSecond = ewma(mapping.PromptTokensPerSecond, promptSample, alpha)
	mapping.MetricsSource = "opportunistic"
	t := at
	mapping.MetricsUpdatedAt = &t
	m.mappings[id] = mapping
	return nil
}

// UpdateMappingEnergyEWMA EWMA-blends a mapping's energy_wh_per_token coefficient
// from a live per-request energy sample, only while the mapping is unlocked. A
// missing or locked mapping is a benign no-op (mirrors the SQL
// metrics_locked = 0 guard).
func (m *MemoryStore) UpdateMappingEnergyEWMA(_ context.Context, id string, sampleWhPerToken, alpha float64, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mapping, ok := m.mappings[id]
	if !ok || mapping.MetricsLocked {
		return nil
	}
	mapping.EnergyWhPerToken = ewma(mapping.EnergyWhPerToken, sampleWhPerToken, alpha)
	mapping.MetricsSource = "energy"
	t := at
	mapping.MetricsUpdatedAt = &t
	m.mappings[id] = mapping
	return nil
}

// UpdateMappingCapacityMetrics sets a mapping's measured concurrency capacity +
// provenance from a capacity benchmark, only while it is unlocked. A missing or
// locked mapping is a benign no-op (mirrors the SQL metrics_locked = 0 guard).
func (m *MemoryStore) UpdateMappingCapacityMetrics(_ context.Context, id string, maxConcurrency, recommendedConcurrency int, genTPSAtCapacity float64, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mapping, ok := m.mappings[id]
	if !ok || mapping.MetricsLocked {
		return nil
	}
	mapping.MaxConcurrency = maxConcurrency
	mapping.RecommendedConcurrency = recommendedConcurrency
	mapping.GenTokensPerSecondAtCapacity = genTPSAtCapacity
	mapping.MetricsSource = "capacity"
	t := at
	mapping.MetricsUpdatedAt = &t
	m.mappings[id] = mapping
	return nil
}

// ClearMappingAudioConcurrency writes the audio ramp pair back to unknown
// (0, ""), leaving every other column and the provenance alone. A missing or
// locked mapping is a benign no-op (mirrors the SQL metrics_locked = 0 guard).
func (m *MemoryStore) ClearMappingAudioConcurrency(_ context.Context, mappingID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mapping, ok := m.mappings[mappingID]
	if !ok || mapping.MetricsLocked {
		return nil
	}
	mapping.AudioRealtimeConcurrency, mapping.AudioConcurrencyLimit = 0, ""
	m.mappings[mappingID] = mapping
	return nil
}

// UpdateMappingAudioMetrics writes one audio benchmark run's measurements, only
// while the mapping is unlocked: a rate of 0, or a TTFA or load time of 0 or
// below, is not measured and keeps the stored field, a positive LoadTimeMS
// also writes LoadTimeMS, the ramp's count and limit are written as a pair, 0
// included, exactly when the run carries a ramp result
// (AudioMetrics.RampMeasured), and whatever is written is stamped with source
// and with at in both MetricsUpdatedAt and AudioMetricsUpdatedAt. A call that
// measured nothing writes nothing, provenance included. A rate or limit
// ValidateAudioMetrics refuses is an error before anything else, exactly as
// the SQL store refuses it before any statement. A missing or locked mapping
// is a benign no-op (mirrors the SQL metrics_locked = 0 guard).
func (m *MemoryStore) UpdateMappingAudioMetrics(_ context.Context, mappingID string, am AudioMetrics, source string, at time.Time) error {
	if err := ValidateAudioMetrics(am); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	mapping, ok := m.mappings[mappingID]
	if !ok || mapping.MetricsLocked || !am.Measured() {
		return nil
	}
	if am.RateX > 0 {
		mapping.AudioRateX = am.RateX
	}
	if am.TTFAMS > 0 {
		mapping.AudioTTFAMS = am.TTFAMS
	}
	if am.RampMeasured() {
		mapping.AudioRealtimeConcurrency = am.RealtimeConcurrency
		mapping.AudioConcurrencyLimit = am.ConcurrencyLimit
	}
	if am.LoadTimeMS > 0 {
		mapping.LoadTimeMS = int(am.LoadTimeMS)
	}
	stamp, audioStamp := at, at
	mapping.MetricsSource = source
	mapping.MetricsUpdatedAt = &stamp
	mapping.AudioMetricsUpdatedAt = &audioStamp
	m.mappings[mappingID] = mapping
	return nil
}

func (m *MemoryStore) MappingByID(_ context.Context, id string) (ModelMapping, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	mapping, ok := m.mappings[id]
	if !ok {
		return ModelMapping{}, storeerr.ErrNotFound
	}
	return mapping, nil
}

func (m *MemoryStore) MappingsByApplication(_ context.Context, applicationID string) ([]ModelMapping, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0)
	for id, mapping := range m.mappings {
		if mapping.ApplicationID == applicationID {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	mappings := make([]ModelMapping, 0, len(ids))
	for _, id := range ids {
		mappings = append(mappings, m.mappings[id])
	}
	return mappings, nil
}

func (m *MemoryStore) MappingsByServer(_ context.Context, serverID string) ([]ModelMapping, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	appIDs := make(map[string]struct{})
	for id, app := range m.applications {
		if app.ServerID == serverID {
			appIDs[id] = struct{}{}
		}
	}
	ids := make([]string, 0)
	for id, mapping := range m.mappings {
		if _, ok := appIDs[mapping.ApplicationID]; ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	mappings := make([]ModelMapping, 0, len(ids))
	for _, id := range ids {
		mappings = append(mappings, m.mappings[id])
	}
	return mappings, nil
}

func (m *MemoryStore) ActiveMappingsForModel(_ context.Context, gatewayModel string, apiFlavor string) ([]MappingCandidate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.mappings))
	for id := range m.mappings {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]MappingCandidate, 0, len(ids))
	for _, id := range ids {
		mapping := m.mappings[id]
		if mapping.Status != ServerStatusActive || mapping.GatewayModelName != gatewayModel {
			continue
		}
		app, ok := m.applications[mapping.ApplicationID]
		if !ok || app.Status != ServerStatusActive || !applicationHasAPIFlavor(app, apiFlavor) {
			continue
		}
		server, ok := m.servers[app.ServerID]
		if !ok {
			continue
		}
		// liveProgressRow defaults to its zero CapabilityRow (Verdict == "")
		// when the mapping has no entry for that capability at all -- the same
		// "absent = never determined" reading the SQL store's LEFT JOIN
		// produces for scanMappingCandidate. LiveProgressSupportFromVerdict is
		// the SAME function the SQL store calls, so the two drivers cannot
		// disagree about what a "no" row or an absent row means (see that
		// function's own doc).
		liveProgressRow := m.mappingCapabilities[id][CapabilityLiveProgress]
		out = append(out, MappingCandidate{
			Server:              copyAIServer(server),
			Application:         copyApplication(app),
			Mapping:             mapping,
			LiveProgressSupport: LiveProgressSupportFromVerdict(liveProgressRow.Verdict),
		})
	}
	return out, nil
}

func (m *MemoryStore) DeleteMapping(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mappings[id]; !ok {
		return storeerr.ErrNotFound
	}
	m.deleteMappingLocked(id)
	return nil
}

// --- Model groups (migration v22) -----------------------------------------

func (m *MemoryStore) CreateModelGroup(_ context.Context, group ModelGroup) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.groups[group.ID]; ok {
		return storeerr.ErrConflict
	}
	if group.FailoverMode == "" {
		group.FailoverMode = "sticky"
	}
	if group.Traversal == "" {
		group.Traversal = "round_robin"
	}
	if group.MemberOrder == "" {
		group.MemberOrder = MemberOrderPriority
	}
	if group.MinSpeedFallback == "" {
		group.MinSpeedFallback = MinSpeedFallbackError
	}
	m.groups[group.ID] = group
	return nil
}

func (m *MemoryStore) UpdateModelGroup(_ context.Context, group ModelGroup) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.groups[group.ID]
	if !ok {
		return storeerr.ErrNotFound
	}
	if group.FailoverMode == "" {
		group.FailoverMode = "sticky"
	}
	if group.Traversal == "" {
		group.Traversal = "round_robin"
	}
	if group.MemberOrder == "" {
		group.MemberOrder = MemberOrderPriority
	}
	if group.MinSpeedFallback == "" {
		group.MinSpeedFallback = MinSpeedFallbackError
	}
	// Mirror the SQL UPDATE which does not touch created_at.
	group.CreatedAt = existing.CreatedAt
	m.groups[group.ID] = group
	return nil
}

func (m *MemoryStore) ModelGroupByID(_ context.Context, id string) (ModelGroup, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	group, ok := m.groups[id]
	if !ok {
		return ModelGroup{}, storeerr.ErrNotFound
	}
	return group, nil
}

func (m *MemoryStore) ModelGroups(_ context.Context) ([]ModelGroup, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ModelGroup, 0, len(m.groups))
	for _, group := range m.groups {
		out = append(out, group)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GatewayModelName != out[j].GatewayModelName {
			return out[i].GatewayModelName < out[j].GatewayModelName
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *MemoryStore) DeleteModelGroup(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.groups[id]; !ok {
		return storeerr.ErrNotFound
	}
	delete(m.groups, id)
	delete(m.groupMembers, id) // cascade (FK on delete cascade)
	return nil
}

// SetGroupMembers atomically REPLACES the members of a group. An unknown group id
// is ErrNotFound (even for an empty set); a duplicate MemberGatewayName within the
// set is ErrConflict (mirrors the unique(group_id, member_gateway_name) constraint).
func (m *MemoryStore) SetGroupMembers(_ context.Context, groupID string, members []GroupMember) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.groups[groupID]; !ok {
		return storeerr.ErrNotFound
	}
	seen := make(map[string]struct{}, len(members))
	stored := make([]GroupMember, 0, len(members))
	for _, member := range members {
		if _, dup := seen[member.MemberGatewayName]; dup {
			return storeerr.ErrConflict
		}
		seen[member.MemberGatewayName] = struct{}{}
		member.GroupID = groupID
		if member.ID == "" {
			member.ID = newGroupMemberID()
		}
		if member.CreatedAt.IsZero() {
			member.CreatedAt = time.Now().UTC()
		}
		stored = append(stored, member)
	}
	m.groupMembers[groupID] = stored
	return nil
}

func (m *MemoryStore) GroupMembersByGroup(_ context.Context, groupID string) ([]GroupMember, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	members := copyGroupMembers(m.groupMembers[groupID])
	sort.Slice(members, func(i, j int) bool {
		if members[i].Priority != members[j].Priority {
			return members[i].Priority < members[j].Priority
		}
		return members[i].ID < members[j].ID
	})
	return members, nil
}

func (m *MemoryStore) ModelSettings(_ context.Context) ([]ModelSetting, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ModelSetting, 0, len(m.modelSettings))
	for _, setting := range m.modelSettings {
		out = append(out, setting)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GatewayModelName < out[j].GatewayModelName })
	return out, nil
}

func (m *MemoryStore) ModelSettingByName(_ context.Context, name string) (ModelSetting, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	setting, ok := m.modelSettings[name]
	if !ok {
		return ModelSetting{}, false, nil
	}
	return setting, true, nil
}

func (m *MemoryStore) UpsertModelSetting(_ context.Context, setting ModelSetting) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if setting.Visibility == "" {
		setting.Visibility = "shown"
	}
	// Mirror the SQL on-conflict upsert which preserves created_at.
	if existing, ok := m.modelSettings[setting.GatewayModelName]; ok {
		setting.CreatedAt = existing.CreatedAt
	}
	m.modelSettings[setting.GatewayModelName] = setting
	return nil
}

// --- Services (Phase 1 service accounts, migration v40) --------------------

func (m *MemoryStore) CreateService(_ context.Context, svc Service) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.services[svc.ID]; ok {
		return storeerr.ErrConflict
	}
	if svc.Status == "" {
		svc.Status = ServerStatusActive
	}
	m.services[svc.ID] = svc
	return nil
}

func (m *MemoryStore) UpdateService(_ context.Context, svc Service) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.services[svc.ID]
	if !ok {
		return storeerr.ErrNotFound
	}
	if svc.Status == "" {
		svc.Status = ServerStatusActive
	}
	// Mirror the SQL UPDATE, which never touches created_at.
	svc.CreatedAt = existing.CreatedAt
	m.services[svc.ID] = svc
	return nil
}

func (m *MemoryStore) ServiceByID(_ context.Context, id string) (Service, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	svc, ok := m.services[id]
	if !ok {
		return Service{}, storeerr.ErrNotFound
	}
	return svc, nil
}

func (m *MemoryStore) Services(_ context.Context) ([]Service, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.services))
	for id := range m.services {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Service, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.services[id])
	}
	return out, nil
}

func (m *MemoryStore) ServicesByDelegate(_ context.Context, userID string) ([]Service, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0)
	for serviceID, delegates := range m.serviceDelegates {
		if _, ok := delegates[userID]; !ok {
			continue
		}
		if _, exists := m.services[serviceID]; exists {
			ids = append(ids, serviceID)
		}
	}
	sort.Strings(ids)
	out := make([]Service, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.services[id])
	}
	return out, nil
}

func (m *MemoryStore) DeleteService(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.services[id]; !ok {
		return storeerr.ErrNotFound
	}
	delete(m.services, id)
	delete(m.serviceDelegates, id)   // cascade (FK on delete cascade)
	delete(m.serviceAllowed, id)     // cascade (FK on delete cascade)
	delete(m.serviceAdminGroups, id) // cascade (FK on delete cascade)
	return nil
}

// SetServiceDelegates atomically REPLACES a service's delegate list. An
// unknown service id is ErrNotFound (even for an empty set, mirroring
// SetGroupMembers); a duplicate UserID within the set is ErrConflict (mirrors
// the service_delegates primary key).
func (m *MemoryStore) SetServiceDelegates(_ context.Context, serviceID string, delegates []ServiceDelegate) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.services[serviceID]; !ok {
		return storeerr.ErrNotFound
	}
	set := make(map[string]bool, len(delegates))
	for _, d := range delegates {
		if _, dup := set[d.UserID]; dup {
			return storeerr.ErrConflict
		}
		set[d.UserID] = d.CanManageSettings
	}
	m.serviceDelegates[serviceID] = set
	return nil
}

func (m *MemoryStore) ServiceDelegates(_ context.Context, serviceID string) ([]ServiceDelegate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.serviceDelegates[serviceID]))
	for userID := range m.serviceDelegates[serviceID] {
		ids = append(ids, userID)
	}
	sort.Strings(ids)
	out := make([]ServiceDelegate, 0, len(ids))
	for _, userID := range ids {
		out = append(out, ServiceDelegate{UserID: userID, CanManageSettings: m.serviceDelegates[serviceID][userID]})
	}
	return out, nil
}

// SetServiceAllowedModels atomically REPLACES a service's model allowlist. An
// unknown service id is ErrNotFound (even for an empty set); a duplicate model
// name within the set is ErrConflict (mirrors the composite primary key).
func (m *MemoryStore) SetServiceAllowedModels(_ context.Context, serviceID string, models []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.services[serviceID]; !ok {
		return storeerr.ErrNotFound
	}
	set := make(map[string]struct{}, len(models))
	for _, name := range models {
		if _, dup := set[name]; dup {
			return storeerr.ErrConflict
		}
		set[name] = struct{}{}
	}
	m.serviceAllowed[serviceID] = set
	return nil
}

func (m *MemoryStore) ServiceAllowedModels(_ context.Context, serviceID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.serviceAllowed[serviceID]))
	for name := range m.serviceAllowed[serviceID] {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// UpdateServiceSystemGroup mirrors the SQL targeted UPDATE: it sets only
// system_group_id. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateServiceSystemGroup(_ context.Context, serviceID, systemGroupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	svc, ok := m.services[serviceID]
	if !ok {
		return storeerr.ErrNotFound
	}
	svc.SystemGroupID = systemGroupID
	m.services[serviceID] = svc
	return nil
}

// SetServiceAdminGroup mirrors the SQL upsert (on-conflict-do-nothing on the
// (service_id, group_id) pair): a re-link keeps the first-seen time. An
// unknown serviceID is ErrNotFound (mirrors the FK violation the SQL store
// surfaces); groupID is an opaque string here — routing.MemoryStore holds no
// user_groups data to validate it against — mirrors SetServerAdminGroup.
func (m *MemoryStore) SetServiceAdminGroup(_ context.Context, serviceID, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.services[serviceID]; !ok {
		return storeerr.ErrNotFound
	}
	groups, ok := m.serviceAdminGroups[serviceID]
	if !ok {
		groups = map[string]time.Time{}
		m.serviceAdminGroups[serviceID] = groups
	}
	if _, had := groups[groupID]; !had {
		groups[groupID] = time.Now().UTC()
	}
	return nil
}

// RemoveServiceAdminGroup mirrors the SQL delete: a no-op (non-error) when
// the link does not exist.
func (m *MemoryStore) RemoveServiceAdminGroup(_ context.Context, serviceID, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if groups, ok := m.serviceAdminGroups[serviceID]; ok {
		delete(groups, groupID)
	}
	return nil
}

// ServiceAdminGroups mirrors the SQL `order by created_at, group_id` listing.
// Always non-nil, empty when none.
func (m *MemoryStore) ServiceAdminGroups(_ context.Context, serviceID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedByFirstSeen(m.serviceAdminGroups[serviceID]), nil
}

// ServicesByAdminGroups mirrors the SQL join+distinct: every service linked
// to ANY of groupIDs, deduped by service id, sorted by id. An empty groupIDs
// returns an empty slice without scanning the map (mirrors the SQL store's
// no-query short-circuit).
func (m *MemoryStore) ServicesByAdminGroups(_ context.Context, groupIDs []string) ([]Service, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(groupIDs) == 0 {
		return make([]Service, 0), nil
	}
	want := make(map[string]struct{}, len(groupIDs))
	for _, id := range groupIDs {
		want[id] = struct{}{}
	}
	ids := make([]string, 0)
	for serviceID, groups := range m.serviceAdminGroups {
		if _, exists := m.services[serviceID]; !exists {
			continue
		}
		for groupID := range groups {
			if _, ok := want[groupID]; ok {
				ids = append(ids, serviceID)
				break
			}
		}
	}
	sort.Strings(ids)
	out := make([]Service, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.services[id])
	}
	return out, nil
}

// --- Resource Groups (Phase 1 management structure, migration v54) --------

func (m *MemoryStore) CreateResourceGroup(_ context.Context, rg ResourceGroup) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.resourceGroups[rg.ID]; ok {
		return storeerr.ErrConflict
	}
	if rg.Status == "" {
		rg.Status = ServerStatusActive
	}
	m.resourceGroups[rg.ID] = rg
	return nil
}

// UpdateResourceGroup mirrors the SQL UPDATE, which never touches created_at
// or system_group_id (system_group_id is written solely via
// UpdateResourceGroupSystemGroup).
func (m *MemoryStore) UpdateResourceGroup(_ context.Context, rg ResourceGroup) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.resourceGroups[rg.ID]
	if !ok {
		return storeerr.ErrNotFound
	}
	if rg.Status == "" {
		rg.Status = ServerStatusActive
	}
	rg.CreatedAt = existing.CreatedAt
	rg.SystemGroupID = existing.SystemGroupID
	m.resourceGroups[rg.ID] = rg
	return nil
}

func (m *MemoryStore) DeleteResourceGroup(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.resourceGroups[id]; !ok {
		return storeerr.ErrNotFound
	}
	delete(m.resourceGroups, id)
	delete(m.resourceGroupAdminGroups, id)       // cascade (FK on delete cascade)
	delete(m.resourceGroupServers, id)           // cascade (FK on delete cascade)
	delete(m.resourceGroupProvisions, id)        // cascade (FK on delete cascade)
	delete(m.resourceGroupStorageProvisions, id) // cascade (FK on delete cascade)
	// resource_group_vendor_accounts is keyed rgID -> accountID, so dropping the
	// group's own entry is the whole cascade (the account side is the reverse
	// loop in DeleteVendorAccount).
	delete(m.resourceGroupVendorAccounts, id) // cascade (FK on delete cascade)
	return nil
}

func (m *MemoryStore) ResourceGroupByID(_ context.Context, id string) (ResourceGroup, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rg, ok := m.resourceGroups[id]
	if !ok {
		return ResourceGroup{}, storeerr.ErrNotFound
	}
	return rg, nil
}

func (m *MemoryStore) ResourceGroups(_ context.Context) ([]ResourceGroup, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.resourceGroups))
	for id := range m.resourceGroups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]ResourceGroup, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.resourceGroups[id])
	}
	return out, nil
}

// UpdateResourceGroupSystemGroup mirrors the SQL targeted UPDATE: it sets
// only system_group_id. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateResourceGroupSystemGroup(_ context.Context, rgID, systemGroupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rg, ok := m.resourceGroups[rgID]
	if !ok {
		return storeerr.ErrNotFound
	}
	rg.SystemGroupID = systemGroupID
	m.resourceGroups[rgID] = rg
	return nil
}

// SetResourceGroupAdminGroup mirrors the SQL upsert (on-conflict-do-nothing
// on the (resource_group_id, group_id) pair): a re-link keeps the first-seen
// time. An unknown rgID is ErrNotFound (mirrors the FK violation the SQL
// store surfaces); groupID is an opaque string here — routing.MemoryStore
// holds no user_groups data to validate it against — mirrors
// SetServiceAdminGroup.
func (m *MemoryStore) SetResourceGroupAdminGroup(_ context.Context, rgID, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.resourceGroups[rgID]; !ok {
		return storeerr.ErrNotFound
	}
	groups, ok := m.resourceGroupAdminGroups[rgID]
	if !ok {
		groups = map[string]time.Time{}
		m.resourceGroupAdminGroups[rgID] = groups
	}
	if _, had := groups[groupID]; !had {
		groups[groupID] = time.Now().UTC()
	}
	return nil
}

// RemoveResourceGroupAdminGroup mirrors the SQL delete: a no-op (non-error)
// when the link does not exist.
func (m *MemoryStore) RemoveResourceGroupAdminGroup(_ context.Context, rgID, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if groups, ok := m.resourceGroupAdminGroups[rgID]; ok {
		delete(groups, groupID)
	}
	return nil
}

// ResourceGroupAdminGroups mirrors the SQL `order by created_at, group_id`
// listing. Always non-nil, empty when none.
func (m *MemoryStore) ResourceGroupAdminGroups(_ context.Context, rgID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedByFirstSeen(m.resourceGroupAdminGroups[rgID]), nil
}

// ResourceGroupsByAdminGroups mirrors the SQL join+distinct: every resource
// group linked to ANY of groupIDs, deduped by resource-group id, sorted by
// id. An empty groupIDs returns an empty slice without scanning the map
// (mirrors the SQL store's no-query short-circuit).
func (m *MemoryStore) ResourceGroupsByAdminGroups(_ context.Context, groupIDs []string) ([]ResourceGroup, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(groupIDs) == 0 {
		return make([]ResourceGroup, 0), nil
	}
	want := make(map[string]struct{}, len(groupIDs))
	for _, id := range groupIDs {
		want[id] = struct{}{}
	}
	ids := make([]string, 0)
	for rgID, groups := range m.resourceGroupAdminGroups {
		if _, exists := m.resourceGroups[rgID]; !exists {
			continue
		}
		for groupID := range groups {
			if _, ok := want[groupID]; ok {
				ids = append(ids, rgID)
				break
			}
		}
	}
	sort.Strings(ids)
	out := make([]ResourceGroup, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.resourceGroups[id])
	}
	return out, nil
}

// SetResourceGroupServer mirrors the SQL upsert (on-conflict-do-nothing on
// the (resource_group_id, server_id) pair): a re-link keeps the first-seen
// time. An unknown rgID or serverID is ErrNotFound (mirrors the FK violation
// the SQL store surfaces on either column).
func (m *MemoryStore) SetResourceGroupServer(_ context.Context, rgID, serverID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.resourceGroups[rgID]; !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.servers[serverID]; !ok {
		return storeerr.ErrNotFound
	}
	servers, ok := m.resourceGroupServers[rgID]
	if !ok {
		servers = map[string]time.Time{}
		m.resourceGroupServers[rgID] = servers
	}
	if _, had := servers[serverID]; !had {
		servers[serverID] = time.Now().UTC()
	}
	return nil
}

// RemoveResourceGroupServer mirrors the SQL delete: a no-op (non-error) when
// the link does not exist.
func (m *MemoryStore) RemoveResourceGroupServer(_ context.Context, rgID, serverID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if servers, ok := m.resourceGroupServers[rgID]; ok {
		delete(servers, serverID)
	}
	return nil
}

// ResourceGroupServers mirrors the SQL `order by created_at, server_id`
// listing. Always non-nil, empty when none.
func (m *MemoryStore) ResourceGroupServers(_ context.Context, rgID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedByFirstSeen(m.resourceGroupServers[rgID]), nil
}

// ResourceGroupsByServer mirrors the SQL join: every resource group serverID
// is a member of, deduped by resource-group id, sorted by id.
func (m *MemoryStore) ResourceGroupsByServer(_ context.Context, serverID string) ([]ResourceGroup, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0)
	for rgID, servers := range m.resourceGroupServers {
		if _, exists := m.resourceGroups[rgID]; !exists {
			continue
		}
		if _, ok := servers[serverID]; ok {
			ids = append(ids, rgID)
		}
	}
	sort.Strings(ids)
	out := make([]ResourceGroup, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.resourceGroups[id])
	}
	return out, nil
}

// SetResourceGroupVendorAccount mirrors the SQL upsert (on-conflict-do-nothing
// on the (resource_group_id, vendor_account_id) pair): a re-link keeps the
// first-seen time. An unknown rgID or accountID is ErrNotFound (mirrors the FK
// violation the SQL store surfaces on either column).
func (m *MemoryStore) SetResourceGroupVendorAccount(_ context.Context, rgID, accountID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.resourceGroups[rgID]; !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.vendorAccounts[accountID]; !ok {
		return storeerr.ErrNotFound
	}
	accounts, ok := m.resourceGroupVendorAccounts[rgID]
	if !ok {
		accounts = map[string]time.Time{}
		m.resourceGroupVendorAccounts[rgID] = accounts
	}
	if _, had := accounts[accountID]; !had {
		accounts[accountID] = time.Now().UTC()
	}
	return nil
}

// RemoveResourceGroupVendorAccount mirrors the SQL delete: a no-op (non-error)
// when the link does not exist.
func (m *MemoryStore) RemoveResourceGroupVendorAccount(_ context.Context, rgID, accountID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if accounts, ok := m.resourceGroupVendorAccounts[rgID]; ok {
		delete(accounts, accountID)
	}
	return nil
}

// ResourceGroupVendorAccounts mirrors the SQL `order by created_at,
// vendor_account_id` listing. Always non-nil, empty when none.
func (m *MemoryStore) ResourceGroupVendorAccounts(_ context.Context, rgID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedByFirstSeen(m.resourceGroupVendorAccounts[rgID]), nil
}

// ResourceGroupsByVendorAccount mirrors the SQL join: every resource group
// accountID is linked into, deduped by resource-group id, sorted by id. The map
// is keyed group-first, so this scans every group.
func (m *MemoryStore) ResourceGroupsByVendorAccount(_ context.Context, accountID string) ([]ResourceGroup, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0)
	for rgID, accounts := range m.resourceGroupVendorAccounts {
		if _, exists := m.resourceGroups[rgID]; !exists {
			continue
		}
		if _, ok := accounts[accountID]; ok {
			ids = append(ids, rgID)
		}
	}
	sort.Strings(ids)
	out := make([]ResourceGroup, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.resourceGroups[id])
	}
	return out, nil
}

// SetResourceGroupProvision mirrors the SQL upsert (on-conflict-do-nothing on
// the (resource_group_id, target_kind, target_id) unique triple): idempotent,
// non-error on a repeat. A missing rgID is ErrNotFound (mirrors the FK
// violation) — targetID carries no FK (polymorphic).
func (m *MemoryStore) SetResourceGroupProvision(_ context.Context, rgID, kind, targetID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.resourceGroups[rgID]; !ok {
		return storeerr.ErrNotFound
	}
	provs, ok := m.resourceGroupProvisions[rgID]
	if !ok {
		provs = map[ResourceGroupProvision]struct{}{}
		m.resourceGroupProvisions[rgID] = provs
	}
	provs[ResourceGroupProvision{Kind: kind, TargetID: targetID}] = struct{}{}
	return nil
}

// RemoveResourceGroupProvision mirrors the SQL delete: a no-op (non-error)
// when the link does not exist.
func (m *MemoryStore) RemoveResourceGroupProvision(_ context.Context, rgID, kind, targetID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if provs, ok := m.resourceGroupProvisions[rgID]; ok {
		delete(provs, ResourceGroupProvision{Kind: kind, TargetID: targetID})
	}
	return nil
}

// SetResourceGroupProvisions atomically REPLACES the whole provisioned-for
// set of rgID (mirrors the SQL delete-then-insert transaction in
// SetResourceGroupProvisions). The resource group must exist (an empty
// provisions on an unknown rgID is still ErrNotFound). A duplicate (kind,
// targetID) pair within provisions collapses naturally (set semantics).
func (m *MemoryStore) SetResourceGroupProvisions(_ context.Context, rgID string, provisions []ResourceGroupProvision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.resourceGroups[rgID]; !ok {
		return storeerr.ErrNotFound
	}
	set := make(map[ResourceGroupProvision]struct{}, len(provisions))
	for _, p := range provisions {
		set[ResourceGroupProvision{Kind: p.Kind, TargetID: p.TargetID}] = struct{}{}
	}
	m.resourceGroupProvisions[rgID] = set
	return nil
}

// ResourceGroupProvisions mirrors the SQL `order by target_kind, target_id`
// listing. Always non-nil, empty when none.
func (m *MemoryStore) ResourceGroupProvisions(_ context.Context, rgID string) ([]ResourceGroupProvision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	provs := m.resourceGroupProvisions[rgID]
	out := make([]ResourceGroupProvision, 0, len(provs))
	for p := range provs {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].TargetID < out[j].TargetID
	})
	return out, nil
}

// ResourceGroupIDsByProvisionTargets mirrors the SQL
// `select distinct resource_group_id ... where target_kind=? and target_id
// in (...)`. An empty targetIDs returns (nil, nil) without scanning — mirrors
// the SQL store's no-query short-circuit.
func (m *MemoryStore) ResourceGroupIDsByProvisionTargets(_ context.Context, kind string, targetIDs []string) ([]string, error) {
	if len(targetIDs) == 0 {
		return nil, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	wanted := make(map[string]struct{}, len(targetIDs))
	for _, id := range targetIDs {
		wanted[id] = struct{}{}
	}
	ids := make([]string, 0)
	for rgID, provs := range m.resourceGroupProvisions {
		if _, exists := m.resourceGroups[rgID]; !exists {
			continue
		}
		for p := range provs {
			if p.Kind != kind {
				continue
			}
			if _, ok := wanted[p.TargetID]; ok {
				ids = append(ids, rgID)
				break
			}
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// SetResourceGroupStorageProvisions mirrors the SQL replace transaction over
// resource_group_storage_provisions.
func (m *MemoryStore) SetResourceGroupStorageProvisions(_ context.Context, rgID string, provisions []ResourceGroupProvision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.resourceGroups[rgID]; !ok {
		return storeerr.ErrNotFound
	}
	set := make(map[ResourceGroupProvision]struct{}, len(provisions))
	for _, p := range provisions {
		set[ResourceGroupProvision{Kind: p.Kind, TargetID: p.TargetID}] = struct{}{}
	}
	m.resourceGroupStorageProvisions[rgID] = set
	return nil
}

// ResourceGroupStorageProvisions mirrors the SQL `order by target_kind,
// target_id` listing. Always non-nil, empty when none.
func (m *MemoryStore) ResourceGroupStorageProvisions(_ context.Context, rgID string) ([]ResourceGroupProvision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	provs := m.resourceGroupStorageProvisions[rgID]
	out := make([]ResourceGroupProvision, 0, len(provs))
	for p := range provs {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].TargetID < out[j].TargetID
	})
	return out, nil
}

// ResourceGroupIDsByStorageProvisionTargets mirrors the SQL reverse lookup over
// the storage-access set; an empty targetIDs returns (nil, nil).
func (m *MemoryStore) ResourceGroupIDsByStorageProvisionTargets(_ context.Context, kind string, targetIDs []string) ([]string, error) {
	if len(targetIDs) == 0 {
		return nil, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	wanted := make(map[string]struct{}, len(targetIDs))
	for _, id := range targetIDs {
		wanted[id] = struct{}{}
	}
	ids := make([]string, 0)
	for rgID, provs := range m.resourceGroupStorageProvisions {
		if _, exists := m.resourceGroups[rgID]; !exists {
			continue
		}
		for p := range provs {
			if p.Kind != kind {
				continue
			}
			if _, ok := wanted[p.TargetID]; ok {
				ids = append(ids, rgID)
				break
			}
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// ProvisionedResourceGroupIDs returns the set of every resource group id that
// carries at least one provision (of any kind).
func (m *MemoryStore) ProvisionedResourceGroupIDs(_ context.Context) (map[string]bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]bool{}
	for rgID, provs := range m.resourceGroupProvisions {
		if len(provs) == 0 {
			continue
		}
		if _, exists := m.resourceGroups[rgID]; !exists {
			continue
		}
		out[rgID] = true
	}
	return out, nil
}

// --- Principal rate/quota/budget limits (migration v41, Phase 2) -----------

func (m *MemoryStore) PrincipalLimits(_ context.Context, principalType, principalID string) (LimitConfig, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	byID, ok := m.principalLimits[principalType]
	if !ok {
		return LimitConfig{}, false, nil
	}
	cfg, ok := byID[principalID]
	if !ok {
		return LimitConfig{}, false, nil
	}
	return cfg, true, nil
}

func (m *MemoryStore) SetPrincipalLimits(_ context.Context, principalType, principalID string, cfg LimitConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	byID, ok := m.principalLimits[principalType]
	if !ok {
		byID = map[string]LimitConfig{}
		m.principalLimits[principalType] = byID
	}
	byID[principalID] = cfg
	return nil
}

func (m *MemoryStore) DeletePrincipalLimits(_ context.Context, principalType, principalID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if byID, ok := m.principalLimits[principalType]; ok {
		delete(byID, principalID)
	}
	return nil
}

// UsageAggregateSince always returns a zero aggregate: the memory store holds
// no usage_events (usage in memory/dev mode is tracked by the separate,
// non-persistent usage.Recorder — see routing.Store.UsageAggregateSince's
// doc). This is an honest no-op, not a stub bug: quota/budget enforcement is a
// persistent-store (sqlite/postgres) feature per the design spec, and the
// memory driver's usage never survives a restart anyway.
func (m *MemoryStore) UsageAggregateSince(_ context.Context, principalType, _ string, _ time.Time) (int64, int64, float64, error) {
	if principalType != PrincipalTypeService && principalType != PrincipalTypeUser {
		return 0, 0, 0, fmt.Errorf("usage aggregate: invalid principal type %q", principalType)
	}
	return 0, 0, 0, nil
}

func newGroupMemberID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "gmem_" + hex.EncodeToString(b[:])
}

func copyGroupMembers(members []GroupMember) []GroupMember {
	return append([]GroupMember(nil), members...)
}

func (m *MemoryStore) UpsertAgentToken(_ context.Context, token AgentToken, secretHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[token.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	for sid, rec := range m.agentTokens {
		if sid != token.ServerID && rec.secretHash == secretHash {
			return storeerr.ErrConflict
		}
	}
	if existing, ok := m.agentTokens[token.ServerID]; ok {
		token.CreatedAt = existing.token.CreatedAt // preserve created_at on rotate
	}
	token.LastUsedAt = nil // reset on create/rotate
	m.agentTokens[token.ServerID] = agentTokenRecord{token: copyAgentToken(token), secretHash: secretHash}
	return nil
}

func (m *MemoryStore) AgentTokenByServer(_ context.Context, serverID string) (AgentToken, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.agentTokens[serverID]
	if !ok {
		return AgentToken{}, false, nil
	}
	return copyAgentToken(rec.token), true, nil
}

func (m *MemoryStore) DeleteAgentTokenByServer(_ context.Context, serverID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.agentTokens, serverID)
	return nil
}

func (m *MemoryStore) LookupAgentToken(_ context.Context, secretHash string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for serverID, rec := range m.agentTokens {
		if rec.secretHash == secretHash {
			now := time.Now().UTC()
			rec.token.LastUsedAt = &now
			m.agentTokens[serverID] = rec
			return serverID, true, nil
		}
	}
	return "", false, nil
}

func affinityKey(affinity RouteAffinity) AffinityKey {
	return AffinityKey{
		APITokenID: affinity.APITokenID,
		Model:      affinity.Model,
		APIFlavor:  affinity.APIFlavor,
		SessionID:  affinity.SessionID,
	}
}

// sortedByFirstSeen returns byID's keys ordered by their recorded time (ties
// broken by id), mirroring the SQL `order by created_at, <id>` convention used
// by ServerAdminGroups/ProjectGroups. Ranging over a nil map (an unknown
// serverID) is a documented no-op, so this returns an empty slice rather than
// erroring.
func sortedByFirstSeen(byID map[string]time.Time) []string {
	out := make([]string, 0, len(byID))
	for id := range byID {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool {
		ti, tj := byID[out[i]], byID[out[j]]
		if ti.Equal(tj) {
			return out[i] < out[j]
		}
		return ti.Before(tj)
	})
	return out
}

// copyVendorAccount is a plain value copy: VendorAccount holds no pointers,
// slices or maps, so a stored/returned account never aliases the caller's.
func copyVendorAccount(a VendorAccount) VendorAccount { return a }

// copyVendorAccountUsage deep-copies the snapshot's three *time.Time fields so a
// stored/returned value never aliases the caller's reset pointers. Every other
// field (the strings and floats, spend control included) is a plain value copy.
func copyVendorAccountUsage(u VendorAccountUsage) VendorAccountUsage {
	u.FiveHourResetAt = copyTimePtr(u.FiveHourResetAt)
	u.WeeklyResetAt = copyTimePtr(u.WeeklyResetAt)
	u.SpendResetAt = copyTimePtr(u.SpendResetAt)
	return u
}

func copyAIServer(host AIServer) AIServer {
	host.LastSeenAt = copyTimePtr(host.LastSeenAt)
	if normalized, err := NormalizeServerRoles(host.Roles); err == nil {
		host.Roles = normalized
	} else {
		host.Roles = []string{ServerRoleAI}
	}
	return host
}

func copyAgentToken(token AgentToken) AgentToken {
	token.LastUsedAt = copyTimePtr(token.LastUsedAt)
	return token
}

func copyTelemetrySample(sample TelemetrySample) TelemetrySample {
	sample.CPUCores = append([]float64(nil), sample.CPUCores...)
	sample.GPUs = append([]GPUSample(nil), sample.GPUs...)
	sample.Net = append([]NetSample(nil), sample.Net...)
	sample.CPUPowerW = copyFloatPtr(sample.CPUPowerW)
	sample.SystemPowerW = copyFloatPtr(sample.SystemPowerW)
	sample.CPUTempC = copyFloatPtr(sample.CPUTempC)
	if sample.Disks != nil {
		disks := make([]DiskSample, len(sample.Disks))
		for i, d := range sample.Disks {
			d.Dirs = append([]string(nil), d.Dirs...)
			d.ReadBytes = copyUint64Ptr(d.ReadBytes)
			d.WriteBytes = copyUint64Ptr(d.WriteBytes)
			disks[i] = d
		}
		sample.Disks = disks
	}
	return sample
}

func copyFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func copyUint64Ptr(p *uint64) *uint64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func copyApplication(app Application) Application {
	app.APIFlavors = append([]string(nil), app.APIFlavors...)
	return app
}

// copyRuntimeSpec returns a spec whose APIFlavors slice is independent of the
// argument's, so a stored/returned spec never aliases the caller's slice.
func copyRuntimeSpec(spec RuntimeSpec) RuntimeSpec {
	spec.APIFlavors = append([]string(nil), spec.APIFlavors...)
	return spec
}

func copyTimePtr(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// UpsertCertificate inserts or replaces the row for cert.Domain, preserving the
// stored CreatedAt on update (mirrors the SQL on-conflict clause). A non-empty
// ServerID naming no known server mirrors the SQL store's foreign-key
// violation (review finding F1.5): without this check, the memory store
// accepted a certificate row for a server that does not exist, which the real
// SQLStore.UpsertCertificate has always rejected -- exactly the class of bug
// that passes every memory-backed test and only fails against a real
// database (see the memory-mode-e2e-misses-fk-and-usage-store-bugs pattern
// elsewhere in this repo).
func (m *MemoryStore) UpsertCertificate(_ context.Context, cert Certificate) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cert.ServerID != "" {
		if _, ok := m.servers[cert.ServerID]; !ok {
			return storeerr.ErrNotFound
		}
	}
	if prev, ok := m.certificates[cert.Domain]; ok {
		cert.CreatedAt = prev.CreatedAt
	}
	m.certificates[cert.Domain] = cert
	return nil
}

// CertificateByDomain returns storeerr.ErrNotFound when no row exists for
// domain.
func (m *MemoryStore) CertificateByDomain(_ context.Context, domain string) (Certificate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cert, ok := m.certificates[domain]
	if !ok {
		return Certificate{}, storeerr.ErrNotFound
	}
	return cert, nil
}

// CertificateByServer returns storeerr.ErrNotFound when serverID is empty or
// no row is linked to it. With more than one row linked to the same server
// (there is no unique constraint on server_id) the lowest domain wins, always
// (review finding F1.4) — a map iteration order is otherwise random, so
// without this the pick would differ from call to call and mirror the SQL
// store's own pre-fix nondeterminism, not fix it.
func (m *MemoryStore) CertificateByServer(_ context.Context, serverID string) (Certificate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if serverID == "" {
		return Certificate{}, storeerr.ErrNotFound
	}
	best := Certificate{}
	found := false
	for _, cert := range m.certificates {
		if cert.ServerID != serverID {
			continue
		}
		if !found || cert.Domain < best.Domain {
			best = cert
			found = true
		}
	}
	if !found {
		return Certificate{}, storeerr.ErrNotFound
	}
	return best, nil
}

// Certificates mirrors the SQL `order by domain`. Always non-nil.
func (m *MemoryStore) Certificates(_ context.Context) ([]Certificate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Certificate, 0, len(m.certificates))
	for _, cert := range m.certificates {
		out = append(out, cert)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Domain < out[j].Domain })
	return out, nil
}

// DeleteCertificate removes the row for domain, if any (a missing row is a
// benign no-op, mirroring the store's other idempotent-on-retry delete
// methods).
func (m *MemoryStore) DeleteCertificate(_ context.Context, domain string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.certificates, domain)
	return nil
}

// --- RuntimeStore (agent-runtime-manager, migration 65, T1) -----------------

// UpsertRuntimeSpec inserts or replaces the launch spec for spec.MappingID.
// MappingID must reference an existing mapping — a hand-rolled FK existence
// check against m.mappings, mirroring CreateApplication/CreateMapping's
// server_id/application_id checks above. Mirrors the SQL upsert's `on
// conflict(mapping_id) do update set ...`: an existing spec for this mapping
// is updated IN PLACE (keeping its stored id and CreatedAt — the SQL update
// set list never touches id or created_at); a spec.ID reused for a DIFFERENT
// mapping is the primary-key collision the SQL insert would raise as a unique
// violation, so it is rejected here too.
func (m *MemoryStore) UpsertRuntimeSpec(_ context.Context, spec RuntimeSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mappings[spec.MappingID]; !ok {
		return storeerr.ErrNotFound
	}
	spec = copyRuntimeSpec(spec)
	// Mirrors the SQL upsert's defaulting: process_tree is NOT NULL with a
	// 'direct' default (migration 113), so an unset field stores direct.
	if spec.ProcessTree == "" {
		spec.ProcessTree = ProcessTreeDirect
	}
	for existingID, existing := range m.runtimeSpecs {
		if existing.MappingID == spec.MappingID {
			spec.ID = existingID
			spec.CreatedAt = existing.CreatedAt
			// RAMMeasuredMB and StartupMeasuredMS are agent-owned: the SQL
			// update set list never touches ram_measured_mb or
			// startup_measured_ms, so an operator re-save (which always arrives
			// with 0) must not erase a measurement here either.
			spec.RAMMeasuredMB = existing.RAMMeasuredMB
			spec.StartupMeasuredMS = existing.StartupMeasuredMS
			m.runtimeSpecs[existingID] = spec
			return nil
		}
	}
	if existing, ok := m.runtimeSpecs[spec.ID]; ok && existing.MappingID != spec.MappingID {
		return storeerr.ErrConflict
	}
	m.runtimeSpecs[spec.ID] = spec
	return nil
}

// RuntimeSpecByMapping returns the spec for mappingID, if any. APIFlavors is
// deep-copied so the returned spec never aliases the stored map value's slice.
func (m *MemoryStore) RuntimeSpecByMapping(_ context.Context, mappingID string) (RuntimeSpec, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, spec := range m.runtimeSpecs {
		if spec.MappingID == mappingID {
			return copyRuntimeSpec(spec), true, nil
		}
	}
	return RuntimeSpec{}, false, nil
}

// RuntimeSpecByID returns the spec for id (the telemetry VRAM write-back
// path's primary-key lookup -- see RuntimeStore.RuntimeSpecByID). APIFlavors
// is deep-copied so the returned spec never aliases the stored map value's
// slice.
func (m *MemoryStore) RuntimeSpecByID(_ context.Context, id string) (RuntimeSpec, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	spec, ok := m.runtimeSpecs[id]
	if !ok {
		return RuntimeSpec{}, false, nil
	}
	return copyRuntimeSpec(spec), true, nil
}

// RuntimeSpecsByApplication lists every spec whose mapping belongs to appID,
// ordered by spec id (mirrors the SQL join's `order by s.id`). Each spec's
// APIFlavors is deep-copied so the returned slice never aliases stored state.
func (m *MemoryStore) RuntimeSpecsByApplication(_ context.Context, appID string) ([]RuntimeSpec, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]RuntimeSpec, 0)
	for _, spec := range m.runtimeSpecs {
		if mapping, ok := m.mappings[spec.MappingID]; ok && mapping.ApplicationID == appID {
			out = append(out, copyRuntimeSpec(spec))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// DeleteRuntimeSpec removes the spec by id, cascading deletion of its GPU
// rows (mirrors agent_runtime_spec_gpus' ON DELETE CASCADE).
func (m *MemoryStore) DeleteRuntimeSpec(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.runtimeSpecs[id]; !ok {
		return storeerr.ErrNotFound
	}
	delete(m.runtimeSpecs, id)
	delete(m.runtimeSpecGPUs, id)
	m.deleteClusterMembersLocked(id)
	return nil
}

// SetRuntimeSpecGPUs atomically replaces specID's whole set of per-GPU VRAM
// rows (mirrors the SQL delete-then-insert transaction; the in-memory
// assignment is already atomic under m.mu). specID must exist.
func (m *MemoryStore) SetRuntimeSpecGPUs(_ context.Context, specID string, gpus []RuntimeSpecGPU) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.runtimeSpecs[specID]; !ok {
		return storeerr.ErrNotFound
	}
	// A duplicate (GPUVendor, GPUIndex) within gpus would hit the composite
	// primary key (spec_id, gpu_vendor, gpu_index) on the SQL side — reject it
	// here too so both backends agree (mirrors sqlite_runtime.go's
	// isUniqueViolation classification for the same insert).
	seen := make(map[GPUKey]struct{}, len(gpus))
	for _, g := range gpus {
		if !addOnce(seen, g.Key()) {
			return storeerr.ErrConflict
		}
	}
	stored := copyRuntimeSpecGPUs(gpus)
	for i := range stored {
		stored[i].SpecID = specID
	}
	m.runtimeSpecGPUs[specID] = stored
	return nil
}

// RuntimeSpecGPUs returns specID's per-GPU VRAM rows ordered by Position,
// with GPUVendor and GPUIndex as a deterministic tiebreak (mirrors the SQL
// `order by position, gpu_vendor, gpu_index`). The slice is deep-copied so the caller cannot alias
// internal state.
func (m *MemoryStore) RuntimeSpecGPUs(_ context.Context, specID string) ([]RuntimeSpecGPU, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := copyRuntimeSpecGPUs(m.runtimeSpecGPUs[specID])
	sort.Slice(out, func(i, j int) bool {
		if out[i].Position != out[j].Position {
			return out[i].Position < out[j].Position
		}
		return lessGPUKey(out[i].Key(), out[j].Key())
	})
	return out, nil
}

// UpdateRuntimeSpecGPUMeasured writes back one agent measurement, touching
// only VRAMMeasuredMB (VRAMEstimateMB, operator-owned, is never written
// here). ErrNotFound when the (specID, key) row does not exist.
func (m *MemoryStore) UpdateRuntimeSpecGPUMeasured(_ context.Context, specID string, key GPUKey, measuredMB int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.runtimeSpecGPUs[specID]
	for i := range rows {
		if rows[i].Key() == key {
			rows[i].VRAMMeasuredMB = measuredMB
			return nil
		}
	}
	return storeerr.ErrNotFound
}

// UpdateRuntimeSpecRAMMeasured writes back the agent's measured host RAM for
// the spec, touching only RAMMeasuredMB (RAMEstimateMB, operator-owned, is
// never written here). ErrNotFound when the spec does not exist. Spec-level --
// the in-memory mirror of the one-column SQL update.
func (m *MemoryStore) UpdateRuntimeSpecRAMMeasured(_ context.Context, specID string, measuredMB int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	spec, ok := m.runtimeSpecs[specID]
	if !ok {
		return storeerr.ErrNotFound
	}
	spec.RAMMeasuredMB = measuredMB
	m.runtimeSpecs[specID] = spec
	return nil
}

// UpdateRuntimeSpecStartupMeasured writes back the agent's measured startup
// time for the spec, touching only StartupMeasuredMS (the operator-owned
// instance settings are never written here). ErrNotFound when the spec does
// not exist -- the in-memory mirror of the one-column SQL update.
func (m *MemoryStore) UpdateRuntimeSpecStartupMeasured(_ context.Context, specID string, ms int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	spec, ok := m.runtimeSpecs[specID]
	if !ok {
		return storeerr.ErrNotFound
	}
	spec.StartupMeasuredMS = ms
	m.runtimeSpecs[specID] = spec
	return nil
}

// copyRuntimeSpecGPUs returns an ALWAYS-non-nil copy of gpus: RuntimeSpecGPUs'
// documented contract (store.go) is "always non-nil, empty when none", which
// the SQL side satisfies via `make([]routing.RuntimeSpecGPU, 0)`. Building
// this with `append([]RuntimeSpecGPU(nil), gpus...)` would silently return a
// bare nil for a nil OR an already-empty gpus (append onto a nil slice
// literal with zero elements to append always yields nil in Go), diverging
// from the SQL store and surfacing downstream as a JSON `null` vs `[]`
// difference. `make` + `copy` always allocates, even for length 0.
func copyRuntimeSpecGPUs(gpus []RuntimeSpecGPU) []RuntimeSpecGPU {
	out := make([]RuntimeSpecGPU, len(gpus))
	copy(out, gpus)
	return out
}

// --- RuntimeStore: co-residency matrix (agent-runtime-manager, Task 2) -----

// SetCoResidencyRules atomically REPLACES appID's whole set of explicit
// co-residency pair rows (mirrors the SQL delete-then-insert transaction; the
// in-memory assignment below is already atomic under m.mu, so no separate
// "delete" step is needed — a failed check leaves the previous set
// untouched, same as a rolled-back SQL transaction). appID must exist
// (ErrNotFound otherwise); every rule's two mapping ids must also exist — a
// hand-rolled FK existence check against m.mappings, mirroring
// UpsertRuntimeSpec's mapping_id check above and the SQL FKs on
// mapping_a_id/mapping_b_id. The store does NOT enforce or rewrite the
// MappingAID < MappingBID canonical ordering — that is portal-level
// validation (Task 6).
func (m *MemoryStore) SetCoResidencyRules(_ context.Context, appID string, rules []CoResidencyRule) error {
	// Verdicts are checked before anything else, like the SQL store does
	// before it opens its transaction: an empty verdict is stored as allow,
	// an unknown one fails the whole call and leaves the previous set intact.
	verdicts := make([]string, len(rules))
	for i, r := range rules {
		v, ok := NormalizeCoResidencyVerdict(r.Verdict)
		if !ok {
			return fmt.Errorf("coresidency rule (%s, %s): invalid verdict %q", r.MappingAID, r.MappingBID, r.Verdict)
		}
		verdicts[i] = v
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.applications[appID]; !ok {
		return storeerr.ErrNotFound
	}
	// An exact-duplicate (MappingAID, MappingBID) pair within rules would hit
	// the composite primary key (application_id, mapping_a_id, mapping_b_id)
	// on the SQL side — reject it here too so both backends agree (mirrors
	// SetRuntimeSpecGPUs/SetServerGPUBudgets' duplicate-index checks, and
	// sqlite_runtime.go's isUniqueViolation classification for the same
	// insert). The portal validates pairs before calling this, so this is not
	// the only guard in production — but a store-level divergence that only
	// the portal's validation hides is exactly the kind that surfaces the
	// first time another caller appears.
	type pairKey struct{ a, b string }
	seen := make(map[pairKey]struct{}, len(rules))
	stored := make([]CoResidencyRule, 0, len(rules))
	for i, r := range rules {
		if _, ok := m.mappings[r.MappingAID]; !ok {
			return storeerr.ErrNotFound
		}
		if _, ok := m.mappings[r.MappingBID]; !ok {
			return storeerr.ErrNotFound
		}
		key := pairKey{a: r.MappingAID, b: r.MappingBID}
		if _, dup := seen[key]; dup {
			return storeerr.ErrConflict
		}
		seen[key] = struct{}{}
		r.ApplicationID = appID
		r.Verdict = verdicts[i]
		stored = append(stored, r)
	}
	m.coresidency[appID] = stored
	return nil
}

// CoResidencyRulesByApplication returns appID's explicit co-residency pair
// rows of both verdicts, ordered by MappingAID then MappingBID (mirrors the
// SQL `order by mapping_a_id, mapping_b_id`). Always non-nil, empty when none.
// The result is a fresh copy (CoResidencyRule has no slice/pointer fields, so
// a plain element copy suffices — mirrors copyRuntimeSpecGPUs' non-nil
// contract).
func (m *MemoryStore) CoResidencyRulesByApplication(_ context.Context, appID string) ([]CoResidencyRule, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]CoResidencyRule, len(m.coresidency[appID]))
	copy(out, m.coresidency[appID])
	sort.Slice(out, func(i, j int) bool {
		if out[i].MappingAID != out[j].MappingAID {
			return out[i].MappingAID < out[j].MappingAID
		}
		return out[i].MappingBID < out[j].MappingBID
	})
	return out, nil
}

// GetCoResidencyMode returns appID's co-residency mode, opt_out until
// SetCoResidencyMode says otherwise (the SQL column's DDL default). An unknown
// application is ErrNotFound, like the SQL read of applications.coresidency_mode.
func (m *MemoryStore) GetCoResidencyMode(_ context.Context, appID string) (CoResidencyMode, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.applications[appID]; !ok {
		return "", storeerr.ErrNotFound
	}
	if mode, ok := m.coresidencyMode[appID]; ok {
		return mode, nil
	}
	return CoResidencyModeOptOut, nil
}

// SetCoResidencyMode changes appID's co-residency mode and nothing else (the
// explicit pair rows and the Application value are untouched). A mode outside
// CoResidencyMode.Valid is rejected before any write; an unknown application is
// ErrNotFound -- the same order and outcomes as the SQL single-column UPDATE.
func (m *MemoryStore) SetCoResidencyMode(_ context.Context, appID string, mode CoResidencyMode) error {
	if !mode.Valid() {
		return fmt.Errorf("invalid coresidency mode %q", mode)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.applications[appID]; !ok {
		return storeerr.ErrNotFound
	}
	m.coresidencyMode[appID] = mode
	return nil
}

// --- RuntimeStore: per-GPU VRAM budgets (agent-runtime-manager, Task 3) ----

// SetServerGPUBudgets atomically REPLACES serverID's whole set of per-GPU
// VRAM budgets (mirrors the SQL delete-then-insert transaction; the
// in-memory assignment below is already atomic under m.mu, so no separate
// "delete" step is needed — a failed check leaves the previous set
// untouched, same as a rolled-back SQL transaction). serverID must exist
// (ErrNotFound otherwise) — a hand-rolled FK existence check against
// m.servers, mirroring SetRuntimeSpecGPUs/SetCoResidencyRules above.
func (m *MemoryStore) SetServerGPUBudgets(_ context.Context, serverID string, budgets []ServerGPUBudget) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[serverID]; !ok {
		return storeerr.ErrNotFound
	}
	// A duplicate (GPUVendor, GPUIndex) within budgets would hit the
	// composite primary key (server_id, gpu_vendor, gpu_index) on the SQL
	// side — reject it here too so both backends agree (mirrors
	// sqlite_runtime.go's isUniqueViolation classification for the same
	// insert).
	seen := make(map[GPUKey]struct{}, len(budgets))
	for _, b := range budgets {
		if !addOnce(seen, GPUKey{Vendor: b.GPUVendor, Index: b.GPUIndex}) {
			return storeerr.ErrConflict
		}
	}
	stored := make([]ServerGPUBudget, len(budgets))
	copy(stored, budgets)
	for i := range stored {
		stored[i].ServerID = serverID
	}
	m.gpuBudgets[serverID] = stored
	return nil
}

// ServerGPUBudgets returns serverID's per-GPU VRAM budgets, ordered by GPU
// vendor, then index (mirrors the SQL `order by gpu_vendor, gpu_index`). Always non-nil, empty when
// none. The result is a fresh copy (ServerGPUBudget has no slice/pointer
// fields, so a plain element copy suffices — mirrors
// CoResidencyRulesByApplication's non-nil contract above).
func (m *MemoryStore) ServerGPUBudgets(_ context.Context, serverID string) ([]ServerGPUBudget, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerGPUBudget, len(m.gpuBudgets[serverID]))
	copy(out, m.gpuBudgets[serverID])
	sort.Slice(out, func(i, j int) bool {
		return lessGPUKey(GPUKey{out[i].GPUVendor, out[i].GPUIndex}, GPUKey{out[j].GPUVendor, out[j].GPUIndex})
	})
	return out, nil
}

// lessGPUKey orders GPU keys by vendor, then index: the SQL `order by
// gpu_vendor, gpu_index`.
func lessGPUKey(a, b GPUKey) bool {
	if a.Vendor != b.Vendor {
		return a.Vendor < b.Vendor
	}
	return a.Index < b.Index
}

// --- RuntimeStore: per-server binary inventory (migration 103) ---------------

// ServerBinaries lists serverID's inventory ordered by path, always non-nil.
func (m *MemoryStore) ServerBinaries(_ context.Context, serverID string) ([]ServerBinary, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerBinary, 0, len(m.serverBinaries[serverID]))
	for _, b := range m.serverBinaries[serverID] {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// ReplaceAgentServerBinaries mirrors the SQL transaction: agent rows missing
// from rows go, surviving paths refresh in place keeping their
// VersionOverride, and a path a manual row owns is skipped.
func (m *MemoryStore) ReplaceAgentServerBinaries(_ context.Context, serverID string, rows []ServerBinary) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[serverID]; !ok {
		return storeerr.ErrNotFound
	}
	existing := m.serverBinaries[serverID]
	reported := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		reported[r.Path] = struct{}{}
	}
	next := make(map[string]ServerBinary, len(existing)+len(rows))
	for path, b := range existing {
		if _, keep := reported[path]; b.Source == BinarySourceManual || keep {
			next[path] = b
		}
	}
	for _, r := range rows {
		prev, had := next[r.Path]
		if had && prev.Source == BinarySourceManual {
			continue
		}
		r.ServerID, r.Source = serverID, BinarySourceAgent
		if had {
			r.VersionOverride = prev.VersionOverride
		} else {
			r.VersionOverride = ""
		}
		next[r.Path] = r
	}
	m.serverBinaries[serverID] = next
	return nil
}

// UpsertManualServerBinary mirrors the SQL upsert guarded by source='manual'.
// A manual row never carries an RPC protocol (the SQL insert writes none).
func (m *MemoryStore) UpsertManualServerBinary(_ context.Context, b ServerBinary) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[b.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	prev, had := m.serverBinaries[b.ServerID][b.Path]
	if had && prev.Source != BinarySourceManual {
		return storeerr.ErrConflict
	}
	b.Source, b.VersionSource, b.RPCProtocol = BinarySourceManual, BinarySourceManual, ""
	if had {
		b.VersionOverride = prev.VersionOverride
	}
	if m.serverBinaries[b.ServerID] == nil {
		m.serverBinaries[b.ServerID] = map[string]ServerBinary{}
	}
	m.serverBinaries[b.ServerID][b.Path] = b
	return nil
}

// DeleteManualServerBinary removes a manual row only.
func (m *MemoryStore) DeleteManualServerBinary(_ context.Context, serverID, path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.serverBinaries[serverID][path]
	if !ok || b.Source != BinarySourceManual {
		return storeerr.ErrNotFound
	}
	delete(m.serverBinaries[serverID], path)
	return nil
}

// SetServerBinaryVersionOverride sets the override on an existing row.
func (m *MemoryStore) SetServerBinaryVersionOverride(_ context.Context, serverID, path, version string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.serverBinaries[serverID][path]
	if !ok {
		return storeerr.ErrNotFound
	}
	b.VersionOverride = version
	m.serverBinaries[serverID][path] = b
	return nil
}

// --- RuntimeStore: file-mode runtime reports (agent-runtime-manager, Task 4) ---

// UpsertServerRuntimeReport stores the latest file-mode runtime report for
// its server. An unknown ServerID classifies as ErrNotFound — a rename-level
// copy of UpsertServerHardware above.
func (m *MemoryStore) UpsertServerRuntimeReport(_ context.Context, report ServerRuntimeReport) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[report.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	m.runtimeReports[report.ServerID] = report
	return nil
}

// ServerRuntimeReportByServer returns the latest runtime report for
// serverID — a rename-level copy of ServerHardwareByServer above.
func (m *MemoryStore) ServerRuntimeReportByServer(_ context.Context, serverID string) (ServerRuntimeReport, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	report, ok := m.runtimeReports[serverID]
	return report, ok, nil
}

// DeleteServerRuntimeReport removes serverID's stored runtime report, if any.
// Idempotent: deleting when none is stored is not an error (issue #260).
func (m *MemoryStore) DeleteServerRuntimeReport(_ context.Context, serverID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.runtimeReports, serverID)
	return nil
}

// --- VendorAccountStore: per-user external AI vendor accounts (migration 82) ---

// CreateVendorAccount stores a new account; a duplicate id is ErrConflict,
// mirroring the vendor_accounts primary key. Like the SQL driver (whose INSERT
// omits those columns) it ignores ShareLevel, SystemGroupID and
// DecisionEmulation: a new account starts at the column DEFAULTs ('none', the
// empty string and 0), so a zero-value struct never stores an empty share level
// and only UpdateVendorAccountDecisionEmulation turns the emulation opt-in on. ShareUsageWithMembers is
// kept as given: the create decides the initial usage opt-in.
func (m *MemoryStore) CreateVendorAccount(_ context.Context, a VendorAccount) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vendorAccounts[a.ID]; ok {
		return storeerr.ErrConflict
	}
	a.ShareLevel = VendorShareLevelNone
	a.SystemGroupID = ""
	a.DecisionEmulation = false
	a.AutoUsageRefresh = false
	m.vendorAccounts[a.ID] = copyVendorAccount(a)
	return nil
}

// UpdateVendorAccount replaces every mutable column of an existing account
// (owner, vendor and created_at are immutable, as in the SQL driver; so are
// ShareLevel and SystemGroupID, which only their narrow writers change). An
// unknown id is ErrNotFound.
func (m *MemoryStore) UpdateVendorAccount(_ context.Context, a VendorAccount) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vendorAccounts[a.ID]
	if !ok {
		return storeerr.ErrNotFound
	}
	cur.AuthType = a.AuthType
	cur.Name = a.Name
	cur.Status = a.Status
	cur.APIKey = a.APIKey
	cur.OAuthTokens = a.OAuthTokens
	cur.ModelPrefix = a.ModelPrefix
	cur.UpdatedAt = a.UpdatedAt
	m.vendorAccounts[a.ID] = copyVendorAccount(cur)
	return nil
}

// UpdateVendorAccountOperateFields writes ONLY the operate columns the patch
// names (name, status, model_prefix) and updated_at of an existing account; every
// other column, the credentials included, is left as the store holds it right now
// (see the store interface). An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateVendorAccountOperateFields(_ context.Context, accountID string, patch VendorAccountOperatePatch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vendorAccounts[accountID]
	if !ok {
		return storeerr.ErrNotFound
	}
	if patch.Name != nil {
		cur.Name = *patch.Name
	}
	if patch.Status != nil {
		cur.Status = *patch.Status
	}
	if patch.ModelPrefix != nil {
		cur.ModelPrefix = *patch.ModelPrefix
	}
	cur.UpdatedAt = patch.UpdatedAt
	m.vendorAccounts[accountID] = copyVendorAccount(cur)
	return nil
}

// SetVendorAccountOAuthTokens writes ONLY the oauth_tokens + updated_at of an
// existing account (the narrow dispatch-time refresh writer; see the store
// interface). An unknown id is ErrNotFound. UpdatedAt is advanced to the store
// clock so the write is observable, mirroring the SQL driver's updated_at = now.
func (m *MemoryStore) SetVendorAccountOAuthTokens(_ context.Context, accountID, sealed string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vendorAccounts[accountID]
	if !ok {
		return storeerr.ErrNotFound
	}
	cur.OAuthTokens = sealed
	cur.UpdatedAt = time.Now().UTC()
	m.vendorAccounts[accountID] = copyVendorAccount(cur)
	return nil
}

// SetVendorAccountStatus writes ONLY the status + updated_at of an existing
// account (the narrow needs_reconnect writer). An unknown id is ErrNotFound.
func (m *MemoryStore) SetVendorAccountStatus(_ context.Context, accountID, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vendorAccounts[accountID]
	if !ok {
		return storeerr.ErrNotFound
	}
	cur.Status = status
	cur.UpdatedAt = time.Now().UTC()
	m.vendorAccounts[accountID] = copyVendorAccount(cur)
	return nil
}

// VendorAccountByID returns the account or ErrNotFound.
func (m *MemoryStore) VendorAccountByID(_ context.Context, id string) (VendorAccount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.vendorAccounts[id]
	if !ok {
		return VendorAccount{}, storeerr.ErrNotFound
	}
	return copyVendorAccount(a), nil
}

// VendorAccounts lists every account, ordered by id.
func (m *MemoryStore) VendorAccounts(_ context.Context) ([]VendorAccount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.vendorAccountsLocked(func(VendorAccount) bool { return true }), nil
}

// VendorAccountsByOwner lists the accounts owned by userID, ordered by id.
func (m *MemoryStore) VendorAccountsByOwner(_ context.Context, userID string) ([]VendorAccount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.vendorAccountsLocked(func(a VendorAccount) bool { return a.OwnerUserID == userID }), nil
}

// vendorAccountsLocked returns the accounts matching keep, sorted by id.
// Callers must hold m.mu (read or write).
func (m *MemoryStore) vendorAccountsLocked(keep func(VendorAccount) bool) []VendorAccount {
	ids := make([]string, 0, len(m.vendorAccounts))
	for id, a := range m.vendorAccounts {
		if keep(a) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	out := make([]VendorAccount, 0, len(ids))
	for _, id := range ids {
		out = append(out, copyVendorAccount(m.vendorAccounts[id]))
	}
	return out
}

// DeleteVendorAccount removes the account and its child rows -- the model
// catalog, the usage snapshot, its admin-group links and its resource-group
// links -- mirroring the SQL drivers' ON DELETE CASCADE FKs. Its share_level /
// system_group_id live on the account record, so they go with it and a re-create
// under the same id starts private. An unknown id is ErrNotFound.
func (m *MemoryStore) DeleteVendorAccount(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vendorAccounts[id]; !ok {
		return storeerr.ErrNotFound
	}
	delete(m.vendorAccounts, id)
	delete(m.vendorAccountModels, id)
	delete(m.vendorAccountUsage, id)
	delete(m.vendorAccountPrices, id)
	delete(m.vendorAccountCreditReadings, id)
	delete(m.vendorAccountCostLimits, id)
	delete(m.vendorAccountAdminGroups, id) // vendor_account_admin_groups (keyed account-first: one delete)
	m.dropVendorAccountFromResourceGroupsLocked(id)
	m.dropVendorAccountFromGroupsLocked(id) // vendor_account_group_members
	return nil
}

// dropVendorAccountFromResourceGroupsLocked removes accountID from EVERY
// resource group's vendor-account set. resourceGroupVendorAccounts is keyed
// resourceGroupID -> accountID (the REVERSE direction from
// vendorAccountAdminGroups' accountID -> groupID), so cascading an account
// delete -- or ClearVendorAccountSharing -- needs a loop over all groups, the
// same shape as the resourceGroupServers loop in DeleteAIServer; mirrors the
// resource_group_vendor_accounts FK ON DELETE CASCADE on vendor_account_id.
// Callers must hold m.mu for writing.
func (m *MemoryStore) dropVendorAccountFromResourceGroupsLocked(accountID string) {
	for _, accounts := range m.resourceGroupVendorAccounts {
		delete(accounts, accountID)
	}
}

// UpdateVendorAccountShareLevel writes ONLY the share level of an existing
// account (verbatim; the service validates it). An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateVendorAccountShareLevel(_ context.Context, id, level string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vendorAccounts[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	cur.ShareLevel = level
	m.vendorAccounts[id] = copyVendorAccount(cur)
	return nil
}

// UpdateVendorAccountShareUsage writes ONLY the share-usage opt-in of an existing
// account. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateVendorAccountShareUsage(_ context.Context, id string, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vendorAccounts[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	cur.ShareUsageWithMembers = enabled
	m.vendorAccounts[id] = copyVendorAccount(cur)
	return nil
}

// UpdateVendorAccountDecisionEmulation writes ONLY the decision-emulation opt-in
// of an existing account. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateVendorAccountDecisionEmulation(_ context.Context, id string, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vendorAccounts[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	cur.DecisionEmulation = enabled
	m.vendorAccounts[id] = copyVendorAccount(cur)
	return nil
}

// SetVendorAccountAutoUsageRefresh writes ONLY the auto-pull switch of an
// existing account. An unknown id is ErrNotFound.
func (m *MemoryStore) SetVendorAccountAutoUsageRefresh(_ context.Context, accountID string, on bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vendorAccounts[accountID]
	if !ok {
		return storeerr.ErrNotFound
	}
	cur.AutoUsageRefresh = on
	m.vendorAccounts[accountID] = copyVendorAccount(cur)
	return nil
}

// UpdateVendorAccountSystemGroup writes ONLY the containment root of an
// existing account. An unknown id is ErrNotFound.
func (m *MemoryStore) UpdateVendorAccountSystemGroup(_ context.Context, id, systemGroupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vendorAccounts[id]
	if !ok {
		return storeerr.ErrNotFound
	}
	cur.SystemGroupID = systemGroupID
	m.vendorAccounts[id] = copyVendorAccount(cur)
	return nil
}

// SetVendorAccountAdminGroup mirrors the SQL upsert (on-conflict-do-nothing on
// the (vendor_account_id, group_id) pair): a re-link keeps the first-seen time.
// An unknown accountID is ErrNotFound (mirrors the FK violation the SQL store
// surfaces); groupID is an opaque string here -- MemoryStore holds no
// user_groups data to validate it against, exactly as for SetServerAdminGroup.
func (m *MemoryStore) SetVendorAccountAdminGroup(_ context.Context, accountID, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vendorAccounts[accountID]; !ok {
		return storeerr.ErrNotFound
	}
	groups, ok := m.vendorAccountAdminGroups[accountID]
	if !ok {
		groups = map[string]time.Time{}
		m.vendorAccountAdminGroups[accountID] = groups
	}
	if _, had := groups[groupID]; !had {
		groups[groupID] = time.Now().UTC()
	}
	return nil
}

// RemoveVendorAccountAdminGroup mirrors the SQL delete: a no-op (non-error)
// when the link does not exist.
func (m *MemoryStore) RemoveVendorAccountAdminGroup(_ context.Context, accountID, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if groups, ok := m.vendorAccountAdminGroups[accountID]; ok {
		delete(groups, groupID)
	}
	return nil
}

// VendorAccountAdminGroups mirrors the SQL `order by created_at, group_id`
// listing. Always non-nil, empty when none.
func (m *MemoryStore) VendorAccountAdminGroups(_ context.Context, accountID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedByFirstSeen(m.vendorAccountAdminGroups[accountID]), nil
}

// VendorAccountsByAdminGroups mirrors the SQL subquery: every account linked to
// ANY of groupIDs, deduped by account id, sorted by id. An empty groupIDs
// returns an empty slice without scanning the map (mirrors the SQL store's
// no-query short-circuit).
func (m *MemoryStore) VendorAccountsByAdminGroups(_ context.Context, groupIDs []string) ([]VendorAccount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(groupIDs) == 0 {
		return make([]VendorAccount, 0), nil
	}
	want := make(map[string]struct{}, len(groupIDs))
	for _, id := range groupIDs {
		want[id] = struct{}{}
	}
	return m.vendorAccountsLocked(func(a VendorAccount) bool {
		for groupID := range m.vendorAccountAdminGroups[a.ID] {
			if _, ok := want[groupID]; ok {
				return true
			}
		}
		return false
	}), nil
}

// ClearVendorAccountSharing returns an account to private: share level 'none',
// the containment root cleared and both link sets emptied. The SQL driver does
// this in one transaction that writes the level FIRST so a torn write still
// leaves the account owner-only; under m.mu the whole call is atomic to every
// other store method, so no such window exists here. An unknown id is
// ErrNotFound; an already-private account is a successful no-op.
func (m *MemoryStore) ClearVendorAccountSharing(_ context.Context, accountID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vendorAccounts[accountID]
	if !ok {
		return storeerr.ErrNotFound
	}
	cur.ShareLevel = VendorShareLevelNone
	cur.SystemGroupID = ""
	m.vendorAccounts[accountID] = copyVendorAccount(cur)
	delete(m.vendorAccountAdminGroups, accountID)
	m.dropVendorAccountFromResourceGroupsLocked(accountID)
	return nil
}

// VendorAccountModels returns accountID's models sorted by GatewayModel. The
// slice is ALWAYS non-nil (empty when there are none) and never aliases stored
// state, matching the SQL driver's `make(..., 0)` + `order by gateway_model`.
func (m *MemoryStore) VendorAccountModels(_ context.Context, accountID string) ([]VendorAccountModel, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rows := m.vendorAccountModels[accountID]
	out := make([]VendorAccountModel, len(rows))
	copy(out, rows)
	sort.Slice(out, func(i, j int) bool { return out[i].GatewayModel < out[j].GatewayModel })
	return out, nil
}

// SetVendorAccountModels atomically replaces accountID's whole model set
// (mirrors the SQL delete-then-insert transaction; the in-memory assignment is
// already atomic under m.mu, and a rejected set leaves the previous one
// untouched, like a rolled-back transaction). The account must exist, and a
// duplicate GatewayModel within the set is ErrConflict (the SQL composite
// primary key).
func (m *MemoryStore) SetVendorAccountModels(_ context.Context, accountID string, models []VendorAccountModel) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vendorAccounts[accountID]; !ok {
		return storeerr.ErrNotFound
	}
	seen := make(map[string]struct{}, len(models))
	stored := make([]VendorAccountModel, 0, len(models))
	for _, model := range models {
		if _, dup := seen[model.GatewayModel]; dup {
			return storeerr.ErrConflict
		}
		seen[model.GatewayModel] = struct{}{}
		model.AccountID = accountID
		stored = append(stored, model)
	}
	m.vendorAccountModels[accountID] = stored
	return nil
}

// UpsertVendorAccountUsage inserts or replaces accountID's single usage-snapshot
// row. The account must exist (an unknown id is ErrNotFound, mirroring the SQL
// FK). The stored value is deep-copied so it never aliases the caller's reset
// pointers.
func (m *MemoryStore) UpsertVendorAccountUsage(_ context.Context, u VendorAccountUsage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vendorAccounts[u.AccountID]; !ok {
		return storeerr.ErrNotFound
	}
	m.vendorAccountUsage[u.AccountID] = copyVendorAccountUsage(u)
	return nil
}

// VendorAccountUsageByID returns accountID's usage snapshot; ok is false when no
// snapshot has been upserted for it yet (not an error). The returned value never
// aliases stored state.
func (m *MemoryStore) VendorAccountUsageByID(_ context.Context, accountID string) (VendorAccountUsage, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.vendorAccountUsage[accountID]
	if !ok {
		return VendorAccountUsage{}, false, nil
	}
	return copyVendorAccountUsage(u), true, nil
}

// VendorAccountPrices returns accountID's price history, ValidFrom ascending
// (ties by insertion order); never nil.
func (m *MemoryStore) VendorAccountPrices(_ context.Context, accountID string) ([]VendorAccountPrice, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	stored := m.vendorAccountPrices[accountID]
	out := make([]VendorAccountPrice, len(stored))
	for i, p := range stored {
		if p.ManualFactor != nil {
			f := *p.ManualFactor
			p.ManualFactor = &f
		}
		out[i] = p
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ValidFrom.Before(out[j].ValidFrom) })
	return out, nil
}

// AddVendorAccountPrice appends a price-history entry. An unknown account is
// ErrNotFound (the FK); a duplicate id is ErrConflict (the primary key).
func (m *MemoryStore) AddVendorAccountPrice(_ context.Context, p VendorAccountPrice) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vendorAccounts[p.AccountID]; !ok {
		return storeerr.ErrNotFound
	}
	for _, list := range m.vendorAccountPrices {
		for _, q := range list {
			if q.ID == p.ID {
				return storeerr.ErrConflict
			}
		}
	}
	if p.ManualFactor != nil {
		f := *p.ManualFactor
		p.ManualFactor = &f
	}
	m.vendorAccountPrices[p.AccountID] = append(m.vendorAccountPrices[p.AccountID], p)
	return nil
}

// AppendVendorCreditReading stores a spend reading. An unknown account is
// ErrNotFound; a repeated (account, At) is ErrConflict (the primary key).
func (m *MemoryStore) AppendVendorCreditReading(_ context.Context, r VendorCreditReading) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vendorAccounts[r.AccountID]; !ok {
		return storeerr.ErrNotFound
	}
	for _, q := range m.vendorAccountCreditReadings[r.AccountID] {
		if q.At.Equal(r.At) {
			return storeerr.ErrConflict
		}
	}
	r.SpendResetAt = copyTimePtr(r.SpendResetAt)
	m.vendorAccountCreditReadings[r.AccountID] = append(m.vendorAccountCreditReadings[r.AccountID], r)
	return nil
}

// VendorCreditReadings returns accountID's readings with At in [from, to], At
// ascending; never nil.
func (m *MemoryStore) VendorCreditReadings(_ context.Context, accountID string, from, to time.Time) ([]VendorCreditReading, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]VendorCreditReading, 0)
	for _, r := range m.vendorAccountCreditReadings[accountID] {
		if r.At.Before(from) || r.At.After(to) {
			continue
		}
		r.SpendResetAt = copyTimePtr(r.SpendResetAt)
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

// PruneVendorCreditReadings drops every reading with At before the cutoff.
func (m *MemoryStore) PruneVendorCreditReadings(_ context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, list := range m.vendorAccountCreditReadings {
		kept := list[:0:0]
		for _, r := range list {
			if !r.At.Before(before) {
				kept = append(kept, r)
			}
		}
		m.vendorAccountCreditReadings[id] = kept
	}
	return nil
}

// --- RPCClusterStore (migration 104) ------------------------------------------

// deleteClusterMembersLocked drops headSpecID's membership and GPU rows
// (agent_runtime_specs delete cascade). Callers hold m.mu for writing.
func (m *MemoryStore) deleteClusterMembersLocked(headSpecID string) {
	delete(m.clusterMembers, headSpecID)
	delete(m.clusterMemberGPUs, headSpecID)
}

// deleteRPCServerStateLocked drops a deleted server's member specs (with their
// GPU rows) and every membership row naming it as member, with that row's GPU
// rows. Callers hold m.mu for writing.
func (m *MemoryStore) deleteRPCServerStateLocked(serverID string) {
	for id, sp := range m.rpcMemberSpecs {
		if sp.ServerID == serverID {
			delete(m.rpcMemberSpecs, id)
			delete(m.rpcMemberSpecGPUs, id)
		}
	}
	for head, members := range m.clusterMembers {
		kept := make([]ClusterMember, 0, len(members))
		gone := map[int]struct{}{}
		for _, mem := range members {
			if mem.ServerID != serverID {
				kept = append(kept, mem)
			} else {
				gone[mem.Position] = struct{}{}
			}
		}
		m.clusterMembers[head] = kept
		// The GPU rows cascade from their member (head, member position).
		gpus := make([]ClusterMemberGPU, 0, len(m.clusterMemberGPUs[head]))
		for _, g := range m.clusterMemberGPUs[head] {
			if _, dropped := gone[g.MemberPosition]; !dropped {
				gpus = append(gpus, g)
			}
		}
		m.clusterMemberGPUs[head] = gpus
	}
}

// UpsertRPCMemberSpec inserts or updates the spec by ID, keeping CreatedAt on
// update. An unknown ServerID is ErrNotFound.
func (m *MemoryStore) UpsertRPCMemberSpec(_ context.Context, s RPCMemberSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.upsertRPCMemberSpecLocked(s)
}

// upsertRPCMemberSpecLocked is UpsertRPCMemberSpec; the caller holds m.mu.
func (m *MemoryStore) upsertRPCMemberSpecLocked(s RPCMemberSpec) error {
	if _, ok := m.servers[s.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	if prev, ok := m.rpcMemberSpecs[s.ID]; ok {
		s.CreatedAt = prev.CreatedAt
	}
	m.rpcMemberSpecs[s.ID] = s
	return nil
}

// RPCMemberSpecByID returns the spec; ok is false when it does not exist.
func (m *MemoryStore) RPCMemberSpecByID(_ context.Context, id string) (RPCMemberSpec, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.rpcMemberSpecs[id]
	return s, ok, nil
}

// RPCMemberSpecsByServer lists serverID's specs ordered by ID, always non-nil.
func (m *MemoryStore) RPCMemberSpecsByServer(_ context.Context, serverID string) ([]RPCMemberSpec, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]RPCMemberSpec, 0)
	for _, s := range m.rpcMemberSpecs {
		if s.ServerID == serverID {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// DeleteRPCMemberSpec removes the spec and its GPU rows.
func (m *MemoryStore) DeleteRPCMemberSpec(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.rpcMemberSpecs[id]; !ok {
		return storeerr.ErrNotFound
	}
	delete(m.rpcMemberSpecs, id)
	delete(m.rpcMemberSpecGPUs, id)
	return nil
}

// SetRPCMemberSpecGPUs replaces specID's GPU rows (a duplicate (GPUVendor,
// GPUIndex) is the primary-key conflict the SQL side reports).
func (m *MemoryStore) SetRPCMemberSpecGPUs(_ context.Context, specID string, gpus []RPCMemberSpecGPU) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.rpcMemberSpecs[specID]; !ok {
		return storeerr.ErrNotFound
	}
	if !uniqueRPCMemberSpecGPUs(gpus) {
		return storeerr.ErrConflict
	}
	m.setRPCMemberSpecGPUsLocked(specID, gpus)
	return nil
}

// uniqueRPCMemberSpecGPUs reports whether every (vendor, index) occurs once.
func uniqueRPCMemberSpecGPUs(gpus []RPCMemberSpecGPU) bool {
	seen := make(map[GPUKey]struct{}, len(gpus))
	for _, g := range gpus {
		if !addOnce(seen, GPUKey{Vendor: g.GPUVendor, Index: g.GPUIndex}) {
			return false
		}
	}
	return true
}

// setRPCMemberSpecGPUsLocked stores gpus as specID's GPU rows; the caller
// holds m.mu and has checked them.
func (m *MemoryStore) setRPCMemberSpecGPUsLocked(specID string, gpus []RPCMemberSpecGPU) {
	stored := make([]RPCMemberSpecGPU, len(gpus))
	for i, g := range gpus {
		g.SpecID = specID
		stored[i] = g
	}
	m.rpcMemberSpecGPUs[specID] = stored
}

// ReplaceRPCMemberSpec stores the spec and its GPU rows under one lock;
// every check runs before either is written.
func (m *MemoryStore) ReplaceRPCMemberSpec(_ context.Context, s RPCMemberSpec, gpus []RPCMemberSpecGPU) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !uniqueRPCMemberSpecGPUs(gpus) {
		return storeerr.ErrConflict
	}
	if err := m.upsertRPCMemberSpecLocked(s); err != nil {
		return err
	}
	m.setRPCMemberSpecGPUsLocked(s.ID, gpus)
	return nil
}

// RPCMemberSpecGPUs lists specID's GPU rows by position, then vendor and
// index.
func (m *MemoryStore) RPCMemberSpecGPUs(_ context.Context, specID string) ([]RPCMemberSpecGPU, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]RPCMemberSpecGPU, len(m.rpcMemberSpecGPUs[specID]))
	copy(out, m.rpcMemberSpecGPUs[specID])
	sort.Slice(out, func(i, j int) bool {
		if out[i].Position != out[j].Position {
			return out[i].Position < out[j].Position
		}
		return lessGPUKey(GPUKey{out[i].GPUVendor, out[i].GPUIndex}, GPUKey{out[j].GPUVendor, out[j].GPUIndex})
	})
	return out, nil
}

// clusterPortTakenLocked reports whether a stored member of another head on
// serverID uses port (the partial unique index on (server_id, port) of
// migration 106). The rows of headSpecID itself are skipped because the call
// replaces them; a repeat within the incoming members is caught by
// checkClusterMembersLocked.
func (m *MemoryStore) clusterPortTakenLocked(headSpecID, serverID string, port int) bool {
	for head, others := range m.clusterMembers {
		if head == headSpecID {
			continue
		}
		for _, o := range others {
			if o.ServerID == serverID && o.Port == port {
				return true
			}
		}
	}
	return false
}

// SetClusterMembers replaces headSpecID's membership and GPU rows, enforcing
// by hand what the tables enforce: the head and every member server exist
// (ErrNotFound), (head, position), a non-empty member_spec_id across all
// heads and a non-zero (server, port) across all heads are unique
// (ErrConflict), and a GPU row needs a membership row of its (head, member
// position) on its server in the same call (ErrNotFound) and a unique
// (member position, vendor, index) (ErrConflict). One server may hold
// several members. Nothing is stored when any check fails.
func (m *MemoryStore) SetClusterMembers(_ context.Context, headSpecID string, members []ClusterMember, gpus []ClusterMemberGPU) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.setClusterMembersLocked(headSpecID, members, gpus)
}

// SetClusterMembersIf compares the stored rows with what the caller read and
// replaces them under the same lock.
func (m *MemoryStore) SetClusterMembersIf(_ context.Context, headSpecID string, expect []ClusterMember, expectGPUs []ClusterMemberGPU, members []ClusterMember, gpus []ClusterMemberGPU) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !clusterMembersAsRead(m.clusterMembers[headSpecID], m.clusterMemberGPUs[headSpecID], expect, expectGPUs) {
		if _, ok := m.runtimeSpecs[headSpecID]; !ok {
			return false, storeerr.ErrNotFound
		}
		return false, nil
	}
	if err := m.setClusterMembersLocked(headSpecID, members, gpus); err != nil {
		return false, err
	}
	return true, nil
}

// clusterMembersAsRead reports whether the stored rows carry the measured
// and run fields of the rows a caller read (see SetClusterMembersIf).
func clusterMembersAsRead(stored []ClusterMember, storedGPUs []ClusterMemberGPU, expect []ClusterMember, expectGPUs []ClusterMemberGPU) bool {
	if len(stored) != len(expect) || len(storedGPUs) != len(expectGPUs) {
		return false
	}
	for _, e := range expect {
		if !slices.ContainsFunc(stored, func(s ClusterMember) bool {
			return s.Position == e.Position && s.RAMMeasuredMB == e.RAMMeasuredMB && s.Stale == e.Stale &&
				s.RunPeakRAMMB == e.RunPeakRAMMB && s.RunHeadInstance == e.RunHeadInstance && s.RunStartedAt.Equal(e.RunStartedAt)
		}) {
			return false
		}
	}
	for _, e := range expectGPUs {
		if !slices.ContainsFunc(storedGPUs, func(s ClusterMemberGPU) bool {
			return s.MemberPosition == e.MemberPosition && s.GPUVendor == e.GPUVendor && s.GPUIndex == e.GPUIndex &&
				s.VRAMMeasuredMB == e.VRAMMeasuredMB &&
				s.RunPeakVRAMMB == e.RunPeakVRAMMB
		}) {
			return false
		}
	}
	return true
}

// setClusterMembersLocked is SetClusterMembers; the caller holds m.mu.
func (m *MemoryStore) setClusterMembersLocked(headSpecID string, members []ClusterMember, gpus []ClusterMemberGPU) error {
	if _, ok := m.runtimeSpecs[headSpecID]; !ok {
		return storeerr.ErrNotFound
	}
	serverAt, err := m.checkClusterMembersLocked(headSpecID, members)
	if err != nil {
		return err
	}
	if err := checkClusterMemberGPUs(serverAt, gpus); err != nil {
		return err
	}
	storedM := make([]ClusterMember, len(members))
	for i, mem := range members {
		mem.HeadSpecID = headSpecID
		storedM[i] = mem
	}
	storedG := make([]ClusterMemberGPU, len(gpus))
	for i, g := range gpus {
		g.HeadSpecID = headSpecID
		storedG[i] = g
	}
	m.clusterMembers[headSpecID] = storedM
	m.clusterMemberGPUs[headSpecID] = storedG
	return nil
}

// checkClusterMembersLocked enforces on members what the tables enforce,
// member by member: the server exists, (head, position) is unique, a
// non-zero port is used once per server (within the call, since one server
// may hold several members of the head, and across the other heads), and a
// manual member spec is used once across all heads. It returns each member's server by position. The caller
// holds m.mu.
func (m *MemoryStore) checkClusterMembersLocked(headSpecID string, members []ClusterMember) (map[int]string, error) {
	serverAt := make(map[int]string, len(members))
	ports := make(map[serverPort]struct{}, len(members))
	specs := make(map[string]struct{}, len(members))
	for _, mem := range members {
		if _, ok := m.servers[mem.ServerID]; !ok {
			return nil, storeerr.ErrNotFound
		}
		if _, dup := serverAt[mem.Position]; dup {
			return nil, storeerr.ErrConflict
		}
		serverAt[mem.Position] = mem.ServerID
		if mem.Port != 0 && (!addOnce(ports, serverPort{mem.ServerID, mem.Port}) ||
			m.clusterPortTakenLocked(headSpecID, mem.ServerID, mem.Port)) {
			return nil, storeerr.ErrConflict
		}
		if mem.MemberSpecID == "" {
			continue
		}
		if !addOnce(specs, mem.MemberSpecID) || m.memberSpecUsedElsewhereLocked(headSpecID, mem.MemberSpecID) {
			return nil, storeerr.ErrConflict
		}
	}
	return serverAt, nil
}

// serverPort is a member's (server, port), unique across all heads for a
// non-zero port.
type serverPort struct {
	serverID string
	port     int
}

// addOnce adds k to set and reports whether it was not there yet.
func addOnce[K comparable](set map[K]struct{}, k K) bool {
	if _, dup := set[k]; dup {
		return false
	}
	set[k] = struct{}{}
	return true
}

// memberSpecUsedElsewhereLocked reports whether a head other than headSpecID
// uses the manual member spec. The caller holds m.mu.
func (m *MemoryStore) memberSpecUsedElsewhereLocked(headSpecID, memberSpecID string) bool {
	for head, others := range m.clusterMembers {
		if head != headSpecID && slices.ContainsFunc(others, func(o ClusterMember) bool { return o.MemberSpecID == memberSpecID }) {
			return true
		}
	}
	return false
}

// clusterMemberGPUKey is the primary key of a member GPU row within its head.
type clusterMemberGPUKey struct {
	position int
	gpu      GPUKey
}

// checkClusterMemberGPUs requires, for each GPU row, a membership row in the
// same call at its member position on its server (ErrNotFound) and a unique
// (member position, vendor, index) (ErrConflict).
func checkClusterMemberGPUs(serverAt map[int]string, gpus []ClusterMemberGPU) error {
	gpuKeys := make(map[clusterMemberGPUKey]struct{}, len(gpus))
	for _, g := range gpus {
		if server, ok := serverAt[g.MemberPosition]; !ok || server != g.ServerID {
			return storeerr.ErrNotFound
		}
		if !addOnce(gpuKeys, clusterMemberGPUKey{g.MemberPosition, GPUKey{Vendor: g.GPUVendor, Index: g.GPUIndex}}) {
			return storeerr.ErrConflict
		}
	}
	return nil
}

func sortClusterMembers(rows []ClusterMember) {
	sort.Slice(rows, func(i, j int) bool { return rows[i].Position < rows[j].Position })
}

// ClusterMembers returns headSpecID's membership by position and its GPU rows
// by member position, position, vendor, index; both are always non-nil.
func (m *MemoryStore) ClusterMembers(_ context.Context, headSpecID string) ([]ClusterMember, []ClusterMemberGPU, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	members := make([]ClusterMember, len(m.clusterMembers[headSpecID]))
	copy(members, m.clusterMembers[headSpecID])
	sortClusterMembers(members)
	gpus := make([]ClusterMemberGPU, len(m.clusterMemberGPUs[headSpecID]))
	copy(gpus, m.clusterMemberGPUs[headSpecID])
	sort.Slice(gpus, func(i, j int) bool {
		a, b := gpus[i], gpus[j]
		if a.MemberPosition != b.MemberPosition {
			return a.MemberPosition < b.MemberPosition
		}
		if a.Position != b.Position {
			return a.Position < b.Position
		}
		return lessGPUKey(GPUKey{a.GPUVendor, a.GPUIndex}, GPUKey{b.GPUVendor, b.GPUIndex})
	})
	return members, gpus, nil
}

// ClusterMembershipsByServer is the reverse index, ordered by head spec ID.
func (m *MemoryStore) ClusterMembershipsByServer(_ context.Context, serverID string) ([]ClusterMember, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ClusterMember, 0)
	for _, members := range m.clusterMembers {
		for _, mem := range members {
			if mem.ServerID == serverID {
				out = append(out, mem)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HeadSpecID < out[j].HeadSpecID })
	return out, nil
}

// ClusterMemberBySpec returns the membership row using the manual member spec.
func (m *MemoryStore) ClusterMemberBySpec(_ context.Context, memberSpecID string) (ClusterMember, bool, error) {
	if memberSpecID == "" {
		return ClusterMember{}, false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, members := range m.clusterMembers {
		for _, mem := range members {
			if mem.MemberSpecID == memberSpecID {
				return mem, true, nil
			}
		}
	}
	return ClusterMember{}, false, nil
}

// clusterMemberIndexLocked returns the index of the row at position among
// headSpecID's members, -1 when there is none. The caller holds m.mu.
func (m *MemoryStore) clusterMemberIndexLocked(headSpecID string, position int) int {
	for i, mem := range m.clusterMembers[headSpecID] {
		if mem.Position == position {
			return i
		}
	}
	return -1
}

// UpdateClusterMemberUsage writes the measured fields while the row is in
// the run upd names, like the SQL update; a GPU row that does not exist is
// skipped.
func (m *MemoryStore) UpdateClusterMemberUsage(_ context.Context, upd ClusterMember, gpus []ClusterMemberGPU) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.clusterMemberIndexLocked(upd.HeadSpecID, upd.Position)
	if idx < 0 {
		return false, storeerr.ErrNotFound
	}
	row := &m.clusterMembers[upd.HeadSpecID][idx]
	if !row.RunStartedAt.Equal(upd.RunStartedAt) {
		return false, nil
	}
	row.RAMMeasuredMB, row.MeasuredAt, row.Stale, row.RunPeakRAMMB = upd.RAMMeasuredMB, upd.MeasuredAt, upd.Stale, upd.RunPeakRAMMB
	stored := m.clusterMemberGPUs[upd.HeadSpecID]
	for _, g := range gpus {
		for i := range stored {
			if stored[i].MemberPosition == upd.Position && stored[i].GPUVendor == g.GPUVendor && stored[i].GPUIndex == g.GPUIndex {
				stored[i].VRAMMeasuredMB, stored[i].RunPeakVRAMMB = g.VRAMMeasuredMB, g.RunPeakVRAMMB
			}
		}
	}
	return true, nil
}

// setClusterMemberRunLocked sets the run of the row at idx of headSpecID and
// clears its run peaks and its GPU rows'. The caller holds m.mu.
func (m *MemoryStore) setClusterMemberRunLocked(headSpecID string, idx int, startedAt time.Time, headInstance int) {
	row := &m.clusterMembers[headSpecID][idx]
	row.RunStartedAt, row.RunHeadInstance, row.RunPeakRAMMB = startedAt, headInstance, 0
	stored := m.clusterMemberGPUs[headSpecID]
	for i := range stored {
		if stored[i].MemberPosition == row.Position {
			stored[i].RunPeakVRAMMB = 0
		}
	}
}

// BeginClusterMemberRun stamps every row of headSpecID with the run.
func (m *MemoryStore) BeginClusterMemberRun(_ context.Context, headSpecID string, startedAt time.Time, headInstance int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.clusterMembers[headSpecID] {
		m.setClusterMemberRunLocked(headSpecID, i, startedAt, headInstance)
	}
	return nil
}

// EndClusterMemberRun clears the row's run when it is the run named.
func (m *MemoryStore) EndClusterMemberRun(_ context.Context, headSpecID string, position int, startedAt time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.clusterMemberIndexLocked(headSpecID, position)
	if idx < 0 {
		return false, storeerr.ErrNotFound
	}
	if !m.clusterMembers[headSpecID][idx].RunStartedAt.Equal(startedAt) {
		return false, nil
	}
	m.setClusterMemberRunLocked(headSpecID, idx, time.Time{}, 0)
	return true, nil
}

// OpenRPCSessionsByMember lists memberServerID's open sessions by head, then
// instance, then Since.
func (m *MemoryStore) OpenRPCSessionsByMember(_ context.Context, memberServerID string) ([]RPCSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]RPCSession, 0)
	for _, s := range m.rpcSessions {
		if s.MemberServerID == memberServerID && s.Until == nil {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].HeadSpecID != out[j].HeadSpecID {
			return out[i].HeadSpecID < out[j].HeadSpecID
		}
		if out[i].Instance != out[j].Instance {
			return out[i].Instance < out[j].Instance
		}
		return out[i].Since.Before(out[j].Since)
	})
	return out, nil
}

// OpenRPCSession appends a session.
func (m *MemoryStore) OpenRPCSession(_ context.Context, s RPCSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.Until != nil {
		u := *s.Until
		s.Until = &u
	}
	m.rpcSessions = append(m.rpcSessions, s)
	return nil
}

// CloseRPCSessions sets Until on the open sessions of (head, instance, member).
func (m *MemoryStore) CloseRPCSessions(_ context.Context, headSpecID string, instance int, memberServerID string, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.rpcSessions {
		s := &m.rpcSessions[i]
		if s.HeadSpecID == headSpecID && s.Instance == instance && s.MemberServerID == memberServerID && s.Until == nil {
			u := until
			s.Until = &u
		}
	}
	return nil
}

// OpenRPCSessions lists every open session by member server, then head,
// instance and Since.
func (m *MemoryStore) OpenRPCSessions(_ context.Context) ([]RPCSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]RPCSession, 0)
	for _, s := range m.rpcSessions {
		if s.Until == nil {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case a.MemberServerID != b.MemberServerID:
			return a.MemberServerID < b.MemberServerID
		case a.HeadSpecID != b.HeadSpecID:
			return a.HeadSpecID < b.HeadSpecID
		case a.Instance != b.Instance:
			return a.Instance < b.Instance
		}
		return a.Since.Before(b.Since)
	})
	return out, nil
}

// PruneRPCSessions deletes the closed sessions whose Until is before before.
func (m *MemoryStore) PruneRPCSessions(_ context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rpcSessions = slices.DeleteFunc(m.rpcSessions, func(s RPCSession) bool {
		return s.Until != nil && s.Until.Before(before)
	})
	return nil
}

// RPCSessionsAt lists the sessions of (head, instance) in force at at, by
// Since then member server ID.
func (m *MemoryStore) RPCSessionsAt(_ context.Context, headSpecID string, instance int, at time.Time) ([]RPCSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]RPCSession, 0)
	for _, s := range m.rpcSessions {
		if s.HeadSpecID != headSpecID || s.Instance != instance || s.Since.After(at) {
			continue
		}
		if s.Until != nil && s.Until.Before(at) {
			continue
		}
		if s.Until != nil {
			u := *s.Until
			s.Until = &u
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Since.Equal(out[j].Since) {
			return out[i].Since.Before(out[j].Since)
		}
		return out[i].MemberServerID < out[j].MemberServerID
	})
	return out, nil
}

// --- RuntimeStore: GPU vendor backfill (#434) ----------------------------------

// BackfillServerGPUVendor mirrors the SQL transaction: everything runs under
// one lock after the checks, so it is atomic here too.
func (m *MemoryStore) BackfillServerGPUVendor(_ context.Context, serverID, vendor string, noteMixed bool) (int, error) {
	if vendor == "" || !ValidGPUVendor(vendor) {
		return 0, fmt.Errorf("backfill gpu vendor: invalid vendor %q", vendor)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[serverID]
	if !ok {
		return 0, storeerr.ErrNotFound
	}
	rewritten := 0
	count := func(n int) { rewritten += n }

	// Spec GPU rows: spec -> mapping -> application -> server.
	for specID, spec := range m.runtimeSpecs {
		mapping, ok := m.mappings[spec.MappingID]
		if !ok {
			continue
		}
		if app, ok := m.applications[mapping.ApplicationID]; !ok || app.ServerID != serverID {
			continue
		}
		rows, n := backfillGPURows(m.runtimeSpecGPUs[specID], vendor,
			func(g *RuntimeSpecGPU) bool { return true },
			func(g *RuntimeSpecGPU) *string { return &g.GPUVendor },
			func(g RuntimeSpecGPU) int { return g.GPUIndex })
		m.runtimeSpecGPUs[specID] = rows
		count(n)
	}
	rows, n := backfillGPURows(m.gpuBudgets[serverID], vendor,
		func(b *ServerGPUBudget) bool { return true },
		func(b *ServerGPUBudget) *string { return &b.GPUVendor },
		func(b ServerGPUBudget) int { return b.GPUIndex })
	m.gpuBudgets[serverID] = rows
	count(n)
	for specID, spec := range m.rpcMemberSpecs {
		if spec.ServerID != serverID {
			continue
		}
		rows, n := backfillGPURows(m.rpcMemberSpecGPUs[specID], vendor,
			func(g *RPCMemberSpecGPU) bool { return true },
			func(g *RPCMemberSpecGPU) *string { return &g.GPUVendor },
			func(g RPCMemberSpecGPU) int { return g.GPUIndex })
		m.rpcMemberSpecGPUs[specID] = rows
		count(n)
	}
	type memberGPUKey struct{ position, index int }
	for head, gpus := range m.clusterMemberGPUs {
		rows, n := backfillGPURows(gpus, vendor,
			func(g *ClusterMemberGPU) bool { return g.ServerID == serverID },
			func(g *ClusterMemberGPU) *string { return &g.GPUVendor },
			func(g ClusterMemberGPU) memberGPUKey { return memberGPUKey{g.MemberPosition, g.GPUIndex} })
		m.clusterMemberGPUs[head] = rows
		count(n)
	}

	server.GPULegacyVendor = vendor
	if rewritten > 0 && noteMixed {
		server.GPUVendorNote = true
	}
	m.servers[serverID] = server
	return rewritten, nil
}

// backfillGPURows rewrites the empty vendor of the rows sel picks to vendor,
// or drops such a row when a picked row of vendor already has its key (the
// explicit row wins). It returns the new rows and how many it rewrote or
// dropped. rows is never aliased: a fresh slice comes back.
func backfillGPURows[T any, K comparable](rows []T, vendor string, sel func(*T) bool, vendorOf func(*T) *string, key func(T) K) ([]T, int) {
	explicit := make(map[K]struct{})
	for i := range rows {
		if sel(&rows[i]) && *vendorOf(&rows[i]) == vendor {
			explicit[key(rows[i])] = struct{}{}
		}
	}
	out := make([]T, 0, len(rows))
	n := 0
	for _, r := range rows {
		if sel(&r) && *vendorOf(&r) == "" {
			n++
			if _, dup := explicit[key(r)]; dup {
				continue
			}
			*vendorOf(&r) = vendor
		}
		out = append(out, r)
	}
	return out, n
}

// ClearServerGPUVendorNote lowers the vendor note and keeps the legacy vendor.
func (m *MemoryStore) ClearServerGPUVendorNote(_ context.Context, serverID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[serverID]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.GPUVendorNote = false
	m.servers[serverID] = server
	return nil
}

// VendorAccountCostLimits lists accountID's cost limits, per_user then total;
// never nil.
func (m *MemoryStore) VendorAccountCostLimits(_ context.Context, accountID string) ([]VendorAccountCostLimit, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]VendorAccountCostLimit, 0, 2)
	for _, scope := range []VendorCostLimitScope{VendorCostLimitPerUser, VendorCostLimitTotal} {
		if l, ok := m.vendorAccountCostLimits[accountID][scope]; ok {
			out = append(out, l)
		}
	}
	return out, nil
}

// SetVendorAccountCostLimit upserts the limit on (account, scope) and stamps
// UpdatedAt. An unknown account is ErrNotFound (the FK).
func (m *MemoryStore) SetVendorAccountCostLimit(_ context.Context, l VendorAccountCostLimit) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vendorAccounts[l.AccountID]; !ok {
		return storeerr.ErrNotFound
	}
	byScope, ok := m.vendorAccountCostLimits[l.AccountID]
	if !ok {
		byScope = map[VendorCostLimitScope]VendorAccountCostLimit{}
		m.vendorAccountCostLimits[l.AccountID] = byScope
	}
	l.UpdatedAt = time.Now().UTC()
	byScope[l.Scope] = l
	return nil
}

// DeleteVendorAccountCostLimit removes one scope's limit; a missing row is nil.
func (m *MemoryStore) DeleteVendorAccountCostLimit(_ context.Context, accountID string, scope VendorCostLimitScope) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.vendorAccountCostLimits[accountID], scope)
	return nil
}

// cloneReasoning copies rs so the store never aliases a caller's Levels slice.
// Levels stays non-nil (an empty slice, not nil) to match the SQL reader.
func cloneReasoning(rs ReasoningSetting) ReasoningSetting {
	rs.Levels = append([]string{}, rs.Levels...)
	return rs
}

// MappingReasoning mirrors the SQL reader: ok is false when there is no row.
func (m *MemoryStore) MappingReasoning(_ context.Context, mappingID string) (ReasoningSetting, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rs, ok := m.mappingReasoning[mappingID]
	if !ok {
		return ReasoningSetting{}, false, nil
	}
	return cloneReasoning(rs), true, nil
}

// MappingReasoningForMappings mirrors the SQL bulk reader: a mapping without a
// row contributes no key.
func (m *MemoryStore) MappingReasoningForMappings(_ context.Context, mappingIDs []string) (map[string]ReasoningSetting, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]ReasoningSetting, len(mappingIDs))
	for _, id := range mappingIDs {
		if rs, ok := m.mappingReasoning[id]; ok {
			out[id] = cloneReasoning(rs)
		}
	}
	return out, nil
}

// UpsertMappingReasoning validates rs and its source and writes it, skipping the write when the
// stored row's source outranks the incoming one (mirrors the SQL on-conflict
// WHERE). The mapping must exist, like UpsertMappingCapabilities.
func (m *MemoryStore) UpsertMappingReasoning(_ context.Context, mappingID string, rs ReasoningSetting) error {
	if err := ValidateReasoningSetting(rs); err != nil {
		return err
	}
	if err := ValidateReasoningSource(rs.Source); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mappings[mappingID]; !ok {
		return storeerr.ErrNotFound
	}
	if existing, ok := m.mappingReasoning[mappingID]; ok &&
		capabilitySourceRank(rs.Source) < capabilitySourceRank(existing.Source) {
		return nil
	}
	m.mappingReasoning[mappingID] = cloneReasoning(rs)
	return nil
}

// DeleteMappingReasoning removes the row; an absent row is a benign no-op.
func (m *MemoryStore) DeleteMappingReasoning(_ context.Context, mappingID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.mappingReasoning, mappingID)
	return nil
}

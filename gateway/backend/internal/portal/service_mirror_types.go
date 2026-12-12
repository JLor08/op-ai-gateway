// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import "time"

// The capability types below mirror server-agent/internal/sample/sample.go
// byte for byte (the modules share no code): JSON names, omitempty and field
// order are a contract. The descriptor types double as the portal's
// MirrorTypes answer.

// MirrorFieldDTO describes one config or target field of a source type
// (sample.MirrorField). Kind is string, url, host_list, enum or pattern.
type MirrorFieldDTO struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Required bool     `json:"required"`
	Enum     []string `json:"enum,omitempty"`
	Pattern  string   `json:"pattern,omitempty"`
	Default  string   `json:"default,omitempty"`
}

// MirrorPresetDTO is a ready-made source of a type (sample.MirrorPreset).
type MirrorPresetDTO struct {
	Name          string            `json:"name"`
	Config        map[string]string `json:"config"`
	RedirectHosts []string          `json:"redirect_hosts"`
	VariantGroup  string            `json:"variant_group,omitempty"`
}

// MirrorTypeDTO is a source type's descriptor (sample.MirrorType).
type MirrorTypeDTO struct {
	Type           string            `json:"type"`
	AdapterVersion int               `json:"adapter_version"`
	Tool           string            `json:"tool,omitempty"`
	ConfigFields   []MirrorFieldDTO  `json:"config_fields"`
	TargetFields   []MirrorFieldDTO  `json:"target_fields"`
	Presets        []MirrorPresetDTO `json:"presets"`
	// Primary marks a type whose profile sources need exactly one primary
	// (the index a target's setup points at); Unverified a type that may
	// store artifacts without a published hash.
	Primary    bool `json:"primary,omitempty"`
	Unverified bool `json:"unverified,omitempty"`
	// OwnPort marks a type whose sources are served on a listener of their
	// own on the client (a registry client addresses a host and port, not a
	// path prefix): its profile sources get a port offset.
	OwnPort bool `json:"own_port,omitempty"`
}

// MirrorCaps is a storage agent's mirror capability block (sample.MirrorCaps).
// UsedBytes: the store's total, each blob counted once (what the cap applies
// to). SpaceExhausted: the store refused a new file for lack of space and no
// room was made since.
type MirrorCaps struct {
	Types          []MirrorTypeDTO     `json:"types"`
	Internet       bool                `json:"internet"`
	MaxBytes       int64               `json:"max_bytes"`
	Tools          map[string]bool     `json:"tools"`
	Usage          []MirrorSourceUsage `json:"usage"`
	Listening      bool                `json:"listening"`
	UsedBytes      int64               `json:"used_bytes"`
	SpaceExhausted bool                `json:"space_exhausted"`
}

// MirrorSourceUsage is one source's store use (sample.MirrorSourceUsage).
type MirrorSourceUsage struct {
	Source       string `json:"source"`
	Entries      int    `json:"entries"`
	Bytes        int64  `json:"bytes"`
	PrefillBytes int64  `json:"prefill_bytes"`
}

// MirrorClientCaps is an agent's mirror client block (sample.MirrorClientCaps).
// ContainerEnv is the environment a container on the Docker bridge passes:
// the agent's own host environment with the bridge address (nil without
// container access).
type MirrorClientCaps struct {
	Port            int                  `json:"port"`
	Listening       bool                 `json:"listening"`
	ContainerAccess bool                 `json:"container_access"`
	BridgeAddr      string               `json:"bridge_addr"`
	ContainerEnv    []string             `json:"container_env,omitempty"`
	KeyHeld         bool                 `json:"key_held"`
	Sources         []MirrorSourceStatus `json:"sources"`
	Config          []MirrorConfigStatus `json:"config"`
	Setup           []MirrorSetupStatus  `json:"setup"`
	// OCIBasePort is the agent's first port of the per-source OCI listeners
	// (a source's port is this plus its port offset).
	OCIBasePort int `json:"oci_base_port,omitempty"`
}

// MirrorSourceStatus is the forwarder's view of one source
// (sample.MirrorSourceStatus).
type MirrorSourceStatus struct {
	Name           string `json:"name"`
	State          string `json:"state"`
	ActiveServerID string `json:"active_server_id,omitempty"`
	// Port is the source's own listener port (an oci source with a usable
	// one); Code is mirror.port_unavailable while that port cannot serve.
	Port int    `json:"port,omitempty"`
	Code string `json:"code,omitempty"`
}

// MirrorConfigStatus is one target's user-level client config
// (sample.MirrorConfigStatus).
type MirrorConfigStatus struct {
	Target string             `json:"target"`
	State  string             `json:"state"`
	Files  []MirrorConfigFile `json:"files"`
}

// MirrorConfigFile is one generated config file (sample.MirrorConfigFile).
type MirrorConfigFile struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

// MirrorSetupStatus is one target's system-level setup
// (sample.MirrorSetupStatus).
type MirrorSetupStatus struct {
	Target      string `json:"target"`
	Binary      string `json:"binary"`
	State       string `json:"state"`
	Port        int    `json:"port"`
	SystemTools bool   `json:"system_tools"`
	Containers  bool   `json:"containers"`
	// Flags are the optional mirror-setup flags the target's binary
	// supports: "hf", "no-pypi", "apt", "oci", "docker".
	Flags []string `json:"flags,omitempty"`
}

// The transfer-document and report types below mirror
// server-agent/internal/transfer/document.go byte for byte, like the
// capability types above (the transfer document embeds them through
// AgentStorageSectionDTO.Mirror, AgentTransferDocumentDTO.Mirror and
// AgentTransferReport.Mirror in service_storage_document.go).

// AgentMirrorServeSectionDTO is a storage server's mirror: the portal's
// internet switch (the agent ANDs it with its local one), retention, the
// sources it serves in priority order, the read-key grants (hashes only), its
// own peer key in plaintext (the bearer it presents to other mirror servers;
// it travels like a copy secret and the agent seals it in its cache), and the
// prefill runs, fills and cache deletes it performs.
type AgentMirrorServeSectionDTO struct {
	Internet     bool                        `json:"internet"`
	Retention    AgentMirrorRetentionDTO     `json:"retention"`
	Sources      []AgentMirrorSourceSpecDTO  `json:"sources"`
	Keys         []AgentMirrorKeyGrantDTO    `json:"keys"`
	PeerKey      string                      `json:"peer_key"`
	Prefill      []AgentMirrorPrefillRunDTO  `json:"prefill"`
	Fills        []AgentMirrorFillDTO        `json:"fills"`
	CacheDeletes []AgentMirrorCacheDeleteDTO `json:"cache_deletes"`
	// CacheEntryDeletes are the exact (one-entry) cache deletes, only for a
	// server that declares mirror_cache_list. They travel apart from
	// CacheDeletes so an agent before 0.31.0 -- which knows only
	// cache_deletes and would read the key as a prefix -- ignores them,
	// also from its disk-cached document after a downgrade. Their results
	// come back in the report's cache_deletes by id.
	CacheEntryDeletes []AgentMirrorCacheEntryDeleteDTO `json:"cache_entry_deletes"`
	// CacheLists are the pending cache list requests (outside the work
	// budget, at most mirrorCacheListMaxPending).
	CacheLists []AgentMirrorCacheListDTO `json:"cache_lists"`
}

// AgentMirrorRetentionDTO is the store's retention: Mode keep or lru,
// MaxBytes the portal cap (0 = none).
type AgentMirrorRetentionDTO struct {
	Mode     string `json:"mode"`
	MaxBytes int64  `json:"max_bytes"`
}

// AgentMirrorSourceSpecDTO is one served source: its name, type, config
// values, redirect hosts and the NAME of the environment variable holding the
// upstream credential (never the credential).
type AgentMirrorSourceSpecDTO struct {
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	Config        map[string]string `json:"config"`
	RedirectHosts []string          `json:"redirect_hosts"`
	CredentialEnv string            `json:"credential_env,omitempty"`
}

// AgentMirrorKeyGrantDTO authorises one read key by its SHA-256 for the
// sources it opens. Kind is ai or storage.
type AgentMirrorKeyGrantDTO struct {
	KeySHA256 string   `json:"key_sha256"`
	Kind      string   `json:"kind"`
	ServerID  string   `json:"server_id"`
	Sources   []string `json:"sources"`
}

// AgentMirrorEndpointDTO is a mirror server's storage listener. ServerName is
// the certificate name TLS is verified against.
type AgentMirrorEndpointDTO struct {
	ServerID   string `json:"server_id"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	TLS        bool   `json:"tls"`
	ServerName string `json:"server_name,omitempty"`
}

// AgentMirrorRouteSourceDTO is one source as a client routes it: Primary
// marks the profile's default index of its type, Endpoints the servers
// serving it in failover order. The gateway always lists them explicitly
// (the AI server's own listener included when it serves the source), so an
// empty list means no server is reachable.
type AgentMirrorRouteSourceDTO struct {
	Name      string                   `json:"name"`
	Type      string                   `json:"type"`
	Primary   bool                     `json:"primary"`
	Endpoints []AgentMirrorEndpointDTO `json:"endpoints"`
	Config    map[string]string        `json:"config,omitempty"`
	// PortOffset, set on a source of an own-port type for an agent that
	// declares mirror_oci_ports, is its listener's offset from the client's
	// OCI base port (nil: the source routes on the main port only).
	PortOffset *int `json:"port_offset,omitempty"`
}

// AgentMirrorPrefillRunDTO is one prefill run a storage server resolves.
type AgentMirrorPrefillRunDTO struct {
	RunID   string                       `json:"run_id"`
	Target  map[string]string            `json:"target"`
	Sources []AgentMirrorRouteSourceDTO  `json:"sources"`
	Entries []AgentMirrorPrefillEntryDTO `json:"entries"`
}

// AgentMirrorPrefillEntryDTO is one prefill list entry.
type AgentMirrorPrefillEntryDTO struct {
	Index int    `json:"index"`
	Type  string `json:"type"`
	Spec  string `json:"spec"`
}

// AgentMirrorFillDTO asks a storage server to take a run's artifacts of one
// source from the holder.
type AgentMirrorFillDTO struct {
	RunID  string                 `json:"run_id"`
	Source string                 `json:"source"`
	Paths  []string               `json:"paths"`
	Holder AgentMirrorEndpointDTO `json:"holder"`
}

// AgentMirrorCacheDeleteDTO asks a storage server to delete a source's store
// entries below Prefix ("" = all of the source). Mirrors the agent's
// MirrorCacheDelete byte for byte; it has no exact flag (an exact delete is
// an AgentMirrorCacheEntryDeleteDTO).
type AgentMirrorCacheDeleteDTO struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Prefix string `json:"prefix"`
}

// AgentMirrorCacheEntryDeleteDTO asks a storage server to delete the one
// store entry of a source whose key is Key. Mirrors the agent's
// MirrorCacheEntryDelete byte for byte.
type AgentMirrorCacheEntryDeleteDTO struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Key    string `json:"key"`
}

// AgentMirrorCacheListDTO asks a storage server to list a source's store
// entries whose key starts with Prefix and sorts after After, at most Limit
// (1..200). Mirrors the agent's MirrorCacheList byte for byte.
type AgentMirrorCacheListDTO struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Prefix string `json:"prefix"`
	After  string `json:"after"`
	Limit  int    `json:"limit"`
}

// AgentMirrorClientSectionDTO is what an AI server's forwarder routes: its
// read key in plaintext (it travels like a copy secret; the agent seals it in
// its cache), whether containers may reach it, and the profile's sources.
type AgentMirrorClientSectionDTO struct {
	ReadKey         string                      `json:"read_key"`
	ContainerAccess bool                        `json:"container_access"`
	Sources         []AgentMirrorRouteSourceDTO `json:"sources"`
}

// AgentMirrorReport is the mirror's upward state: the prefill runs, fills and
// cache deletes still in the document.
type AgentMirrorReport struct {
	Prefill      []AgentMirrorPrefillResult     `json:"prefill"`
	Fills        []AgentMirrorFillResult        `json:"fills"`
	CacheDeletes []AgentMirrorCacheDeleteResult `json:"cache_deletes"`
	CacheLists   []AgentMirrorCacheListResult   `json:"cache_lists"`
}

// AgentMirrorPrefillResult is one prefill run's progress or outcome.
type AgentMirrorPrefillResult struct {
	RunID     string                          `json:"run_id"`
	State     string                          `json:"state"`
	Code      string                          `json:"code,omitempty"`
	Entries   []AgentMirrorPrefillEntryResult `json:"entries"`
	Artifacts []AgentMirrorArtifacts          `json:"artifacts"`
}

// AgentMirrorPrefillEntryResult is one prefill entry's outcome.
type AgentMirrorPrefillEntryResult struct {
	Index   int    `json:"index"`
	State   string `json:"state"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// AgentMirrorArtifacts are the paths of one source a prefill run stored,
// grouped by the server whose store took them (empty: the resolver).
type AgentMirrorArtifacts struct {
	Source         string   `json:"source"`
	HolderServerID string   `json:"holder_server_id"`
	Paths          []string `json:"paths"`
}

// AgentMirrorFillResult is one fill's progress or outcome.
type AgentMirrorFillResult struct {
	RunID  string `json:"run_id"`
	Source string `json:"source"`
	State  string `json:"state"`
	Done   int    `json:"done"`
	Failed int    `json:"failed"`
	Code   string `json:"code,omitempty"`
}

// AgentMirrorCacheDeleteResult is one cache delete's outcome.
type AgentMirrorCacheDeleteResult struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Entries int    `json:"entries"`
	Bytes   int64  `json:"bytes"`
}

// AgentMirrorCacheEntryDTO is one store entry of a cache list result.
type AgentMirrorCacheEntryDTO struct {
	Key        string    `json:"key"`
	Size       int64     `json:"size"`
	Kind       string    `json:"kind"`
	Origin     string    `json:"origin"`
	FetchedAt  time.Time `json:"fetched_at"`
	LastAccess time.Time `json:"last_access"`
	Unverified bool      `json:"unverified"`
}

// AgentMirrorCacheListResult is one cache list's outcome: State done or
// failed (with Code), the entries of the page, Next (the last key when more
// match, else "") and Matched (all matching entries). One result is at most
// 64 KiB encoded (the agent's MaxCacheListResultBytes).
type AgentMirrorCacheListResult struct {
	ID      string                     `json:"id"`
	State   string                     `json:"state"`
	Code    string                     `json:"code,omitempty"`
	Entries []AgentMirrorCacheEntryDTO `json:"entries"`
	Next    string                     `json:"next"`
	Matched int                        `json:"matched"`
}

// MirrorServerRefDTO names a server in a mirror answer.
type MirrorServerRefDTO struct {
	ServerID string `json:"server_id"`
	Name     string `json:"name"`
}

// MirrorServedByDTO is one storage server serving a source, with its priority.
type MirrorServedByDTO struct {
	ServerID string `json:"server_id"`
	Name     string `json:"name"`
	Priority int    `json:"priority"`
}

// MirrorSourceDTO is a source as the portal shows it.
type MirrorSourceDTO struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Type          string              `json:"type"`
	Config        map[string]string   `json:"config"`
	RedirectHosts []string            `json:"redirect_hosts"`
	VariantGroup  string              `json:"variant_group"`
	Sync          bool                `json:"sync"`
	ServedBy      []MirrorServedByDTO `json:"served_by"`
	CreatedAt     time.Time           `json:"created_at"`
	UpdatedAt     time.Time           `json:"updated_at"`
}

// MirrorSourceRequest creates or replaces a source.
type MirrorSourceRequest struct {
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	Config        map[string]string `json:"config"`
	RedirectHosts []string          `json:"redirect_hosts"`
	VariantGroup  string            `json:"variant_group"`
	Sync          bool              `json:"sync"`
}

// MirrorProfileSourceDTO is one source of a profile, in profile order.
type MirrorProfileSourceDTO struct {
	SourceID string `json:"source_id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Primary  bool   `json:"primary"`
	// PortOffset is the gateway-assigned offset of the source's own
	// listener on the profile's AI servers (a source of an own-port type);
	// absent for any other source.
	PortOffset *int `json:"port_offset,omitempty"`
}

// MirrorProfileSourceRequest is one source of a profile request. It carries
// no port offset: the gateway assigns those (assignMirrorPortOffsets).
type MirrorProfileSourceRequest struct {
	SourceID string `json:"source_id"`
	Primary  bool   `json:"primary"`
}

// MirrorPrefillEntryDTO is one prefill list entry.
type MirrorPrefillEntryDTO struct {
	Type string `json:"type"`
	Spec string `json:"spec"`
}

// MirrorProfileDTO is a profile as the portal shows it, with the servers it
// is assigned to.
type MirrorProfileDTO struct {
	ID              string                   `json:"id"`
	Name            string                   `json:"name"`
	Target          map[string]string        `json:"target"`
	Sources         []MirrorProfileSourceDTO `json:"sources"`
	Prefill         []MirrorPrefillEntryDTO  `json:"prefill"`
	AssignedServers []MirrorServerRefDTO     `json:"assigned_servers"`
	CreatedAt       time.Time                `json:"created_at"`
	UpdatedAt       time.Time                `json:"updated_at"`
}

// MirrorProfileRequest creates or replaces a profile.
type MirrorProfileRequest struct {
	Name    string                       `json:"name"`
	Target  map[string]string            `json:"target"`
	Sources []MirrorProfileSourceRequest `json:"sources"`
	Prefill []MirrorPrefillEntryDTO      `json:"prefill"`
}

// StorageMirrorSourceDTO is one source a storage server serves.
type StorageMirrorSourceDTO struct {
	SourceID      string `json:"source_id"`
	Name          string `json:"name"`
	Type          string `json:"type"`
	Priority      int    `json:"priority"`
	CredentialEnv string `json:"credential_env"`
}

// StorageMirrorAgentDTO is what the storage agent reports about its mirror:
// whether it declared mirror_serve and reported a mirror block, its local
// internet switch and cap, its prefill tools, its listener, its usage per
// source, its store's total with each blob counted once (UsedBytes, compared
// with the cap; the per-source usage counts a shared blob per source) and
// whether its store refused a file for lack of space (SpaceExhausted, the
// portal's "store full" warning).
type StorageMirrorAgentDTO struct {
	Declared       bool                `json:"declared"`
	Reported       bool                `json:"reported"`
	LocalInternet  bool                `json:"local_internet"`
	LocalMaxBytes  int64               `json:"local_max_bytes"`
	Tools          map[string]bool     `json:"tools"`
	Listening      bool                `json:"listening"`
	Usage          []MirrorSourceUsage `json:"usage"`
	UsedBytes      int64               `json:"used_bytes"`
	SpaceExhausted bool                `json:"space_exhausted"`
}

// StorageMirrorDTO is a storage server's mirror: its portal settings, the
// sources it serves, the agent's report, the effective internet switch
// (portal AND local) and when its peer key was issued (nil: none).
type StorageMirrorDTO struct {
	ServerID          string                   `json:"server_id"`
	Internet          bool                     `json:"internet"`
	EffectiveInternet bool                     `json:"effective_internet"`
	Retention         string                   `json:"retention"`
	MaxBytes          int64                    `json:"max_bytes"`
	Sources           []StorageMirrorSourceDTO `json:"sources"`
	Agent             StorageMirrorAgentDTO    `json:"agent"`
	PeerKeyCreatedAt  *time.Time               `json:"peer_key_created_at"`
	CanManage         bool                     `json:"can_manage"`
}

// StorageMirrorSourceRequest is one served source of a settings request.
type StorageMirrorSourceRequest struct {
	SourceID      string `json:"source_id"`
	Priority      int    `json:"priority"`
	CredentialEnv string `json:"credential_env"`
}

// StorageMirrorRequest replaces a storage server's mirror settings and served
// sources. An empty retention means keep.
type StorageMirrorRequest struct {
	Internet  bool                         `json:"internet"`
	Retention string                       `json:"retention"`
	MaxBytes  int64                        `json:"max_bytes"`
	Sources   []StorageMirrorSourceRequest `json:"sources"`
}

// MirrorSetupCommandDTO is the one-time system setup command of one target.
// AptToggles is true when the command carries --apt (the portal offers
// --exclusive and --apt-ignore-valid-until for it), DockerRestart when it
// carries --docker (the Docker daemon needs a restart to use the mirror).
type MirrorSetupCommandDTO struct {
	Target        string `json:"target"`
	Command       string `json:"command"`
	AptToggles    bool   `json:"apt_toggles"`
	DockerRestart bool   `json:"docker_restart"`
}

// MirrorOCIRouteDTO is one oci source of an AI server's profile as its
// clients reach it: the forwarder port on the server (0 while the agent
// binds none for it), the upstream registry (the source's base_url host) and
// whether it is Docker Hub's source (library_prefix).
type MirrorOCIRouteDTO struct {
	Source    string `json:"source"`
	Port      int    `json:"port"`
	Registry  string `json:"registry"`
	DockerHub bool   `json:"docker_hub"`
}

// ServerMirrorDTO is an AI server's mirror: its profile (nil: none), container
// access, when its read key was issued (nil: none), whether the agent declared
// mirror_client, the agent's client report (nil until one), the setup
// commands (only while a profile is assigned), the names of the profile's
// sources the server has no network path to (the document routes them with
// endpoints: []; the portal shows mirror.no_network_path) and the oci
// routes (the profile's oci sources with their ports; empty without). The
// environment containers pass is the agent's own (Client.ContainerEnv).
type ServerMirrorDTO struct {
	ServerID        string                  `json:"server_id"`
	ProfileID       *string                 `json:"profile_id"`
	ProfileName     string                  `json:"profile_name"`
	ContainerAccess bool                    `json:"container_access"`
	KeyCreatedAt    *time.Time              `json:"key_created_at"`
	Declared        bool                    `json:"declared"`
	Client          *MirrorClientCaps       `json:"client"`
	SetupCommands   []MirrorSetupCommandDTO `json:"setup_commands"`
	NoNetworkPath   []string                `json:"no_network_path"`
	OCIRoutes       []MirrorOCIRouteDTO     `json:"oci_routes"`
}

// ServerMirrorRequest assigns a profile (nil or "": none, which removes the
// read key) and the container-access flag. ContainerAccess is ignored when
// ProfileID is nil or "": the flag lives on the read key, which goes with the
// assignment.
type ServerMirrorRequest struct {
	ProfileID       *string `json:"profile_id"`
	ContainerAccess bool    `json:"container_access"`
}

// MirrorPrefillResultDTO is one prefill entry's outcome, by its position in
// the profile's list when the run started, with that entry's type and spec
// (empty when unknown). State is ok or failed.
type MirrorPrefillResultDTO struct {
	Position int    `json:"position"`
	Type     string `json:"type"`
	Spec     string `json:"spec"`
	State    string `json:"state"`
	Code     string `json:"code"`
	Message  string `json:"message"`
}

// MirrorPrefillFillDTO is one fill of a run: the server taking a source's
// artifacts from the holder, how many paths it takes, and its progress.
// State is queued, running, done or failed.
type MirrorPrefillFillDTO struct {
	ServerID       string `json:"server_id"`
	Name           string `json:"name"`
	Source         string `json:"source"`
	HolderServerID string `json:"holder_server_id"`
	Paths          int    `json:"paths"`
	State          string `json:"state"`
	Done           int    `json:"done"`
	Failed         int    `json:"failed"`
	Code           string `json:"code"`
}

// MirrorPrefillRunDTO is a prefill run of a profile: its resolver (empty when
// none could be chosen), state (queued, resolving, filling, done or failed)
// and failure code, what started it (manual or list_changed), its per-entry
// results with the count of failed entries, and its fills.
type MirrorPrefillRunDTO struct {
	ID               string                   `json:"id"`
	ProfileID        string                   `json:"profile_id"`
	ResolverServerID string                   `json:"resolver_server_id"`
	ResolverName     string                   `json:"resolver_name"`
	State            string                   `json:"state"`
	Code             string                   `json:"code"`
	TriggerKind      string                   `json:"trigger_kind"`
	CreatedAt        time.Time                `json:"created_at"`
	StartedAt        *time.Time               `json:"started_at"`
	FinishedAt       *time.Time               `json:"finished_at"`
	Results          []MirrorPrefillResultDTO `json:"results"`
	FailedEntries    int                      `json:"failed_entries"`
	Fills            []MirrorPrefillFillDTO   `json:"fills"`
}

// MirrorCacheDeleteDTO is a delete of a source's cache entries below Prefix
// ("" = all of the source) on one storage server. State is queued until the
// agent reports it done or failed, with the counts it removed.
type MirrorCacheDeleteDTO struct {
	ID         string     `json:"id"`
	ServerID   string     `json:"server_id"`
	Source     string     `json:"source"`
	Prefix     string     `json:"prefix"`
	Exact      bool       `json:"exact"`
	State      string     `json:"state"`
	Entries    int64      `json:"entries"`
	Bytes      int64      `json:"bytes"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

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
}

// MirrorCaps is a storage agent's mirror capability block (sample.MirrorCaps).
type MirrorCaps struct {
	Types     []MirrorTypeDTO     `json:"types"`
	Internet  bool                `json:"internet"`
	MaxBytes  int64               `json:"max_bytes"`
	Tools     map[string]bool     `json:"tools"`
	Usage     []MirrorSourceUsage `json:"usage"`
	Listening bool                `json:"listening"`
}

// MirrorSourceUsage is one source's store use (sample.MirrorSourceUsage).
type MirrorSourceUsage struct {
	Source       string `json:"source"`
	Entries      int    `json:"entries"`
	Bytes        int64  `json:"bytes"`
	PrefillBytes int64  `json:"prefill_bytes"`
}

// MirrorClientCaps is an agent's mirror client block (sample.MirrorClientCaps).
type MirrorClientCaps struct {
	Port            int                  `json:"port"`
	Listening       bool                 `json:"listening"`
	ContainerAccess bool                 `json:"container_access"`
	BridgeAddr      string               `json:"bridge_addr"`
	KeyHeld         bool                 `json:"key_held"`
	Sources         []MirrorSourceStatus `json:"sources"`
	Config          []MirrorConfigStatus `json:"config"`
	Setup           []MirrorSetupStatus  `json:"setup"`
}

// MirrorSourceStatus is the forwarder's view of one source
// (sample.MirrorSourceStatus).
type MirrorSourceStatus struct {
	Name           string `json:"name"`
	State          string `json:"state"`
	ActiveServerID string `json:"active_server_id,omitempty"`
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
}

// MirrorProfileSourceRequest is one source of a profile request.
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
// internet switch and cap, its prefill tools, its listener and its usage per
// source.
type StorageMirrorAgentDTO struct {
	Declared      bool                `json:"declared"`
	Reported      bool                `json:"reported"`
	LocalInternet bool                `json:"local_internet"`
	LocalMaxBytes int64               `json:"local_max_bytes"`
	Tools         map[string]bool     `json:"tools"`
	Listening     bool                `json:"listening"`
	Usage         []MirrorSourceUsage `json:"usage"`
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
type MirrorSetupCommandDTO struct {
	Target  string `json:"target"`
	Command string `json:"command"`
}

// ServerMirrorDTO is an AI server's mirror: its profile (nil: none), container
// access, when its read key was issued (nil: none), whether the agent declared
// mirror_client, the agent's client report (nil until one), and the setup
// commands (only while a profile is assigned).
type ServerMirrorDTO struct {
	ServerID        string                  `json:"server_id"`
	ProfileID       *string                 `json:"profile_id"`
	ProfileName     string                  `json:"profile_name"`
	ContainerAccess bool                    `json:"container_access"`
	KeyCreatedAt    *time.Time              `json:"key_created_at"`
	Declared        bool                    `json:"declared"`
	Client          *MirrorClientCaps       `json:"client"`
	SetupCommands   []MirrorSetupCommandDTO `json:"setup_commands"`
}

// ServerMirrorRequest assigns a profile (nil or "": none, which removes the
// read key) and the container-access flag. ContainerAccess is ignored when
// ProfileID is nil or "": the flag lives on the read key, which goes with the
// assignment.
type ServerMirrorRequest struct {
	ProfileID       *string `json:"profile_id"`
	ContainerAccess bool    `json:"container_access"`
}

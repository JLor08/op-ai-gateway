// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package sample defines the ServerAgent telemetry wire types. Their JSON
// tags match the gateway's agentTelemetryRequest/agentHostReport/agentNetReport/
// agentGPUReport contract byte-for-byte; the agent sends only host+gpus (plus
// the minimal legacy fields) and the gateway derives cpu_load/ram_*/vram_*/
// gpu_count from them.
package sample

import (
	"encoding/json"
	"strings"
	"time"
)

// Sample is one telemetry observation the agent POSTs to the gateway.
type Sample struct {
	ReportedAt     time.Time       `json:"reported_at"`
	AgentVersion   string          `json:"agent_version"`
	OS             string          `json:"os"`
	Arch           string          `json:"arch"`
	ActiveRequests int             `json:"active_requests"`
	QueueDepth     int             `json:"queue_depth"`
	ProviderHealth json.RawMessage `json:"provider_health"`
	Capabilities   json.RawMessage `json:"capabilities"`
	Host           *Host           `json:"host,omitempty"`
	GPUs           []GPU           `json:"gpus"`
	// LoadedModels is the set of model names the agent scraped as currently
	// loaded from a configured model-status endpoint. Optional; empty when no
	// status URL is configured or the scrape found nothing. The gateway treats a
	// fresh agent report as authoritative for the server's applications.
	LoadedModels []string `json:"loaded_models"`
	// CertFingerprint/CertNotAfter/CertMode/CertCAFingerprints report what this
	// agent has ACTUALLY installed (Phase 2 certificate distribution): the leaf
	// fingerprint currently written to disk, that leaf's parsed not_after (zero
	// = none installed / unknown), the configured cert_mode, and the
	// fingerprints of every root currently in ca.pem. All additive; populated
	// from the certinstall.Report the agent's certificate sync loop last
	// produced (idiom: LoadedModels above -- optional, gateway-decoded the
	// same way a legacy payload without them still decodes).
	CertFingerprint    string    `json:"cert_fingerprint"`
	CertNotAfter       time.Time `json:"cert_not_after"`
	CertMode           string    `json:"cert_mode"`
	CertCAFingerprints []string  `json:"cert_ca_fingerprints"`
	// ProxyRoutes reports the observed state of this agent's TLS-terminating
	// reverse-proxy routes (Certificates P4 Task 2's proxy.Manager.Status()),
	// populated by the collector only for cert_mode=proxy. omitempty: nil for
	// every off/files agent (no proxy Manager at all), so this field is a pure
	// addition -- byte-neutral for every pre-existing agent's telemetry shape.
	ProxyRoutes []ProxyRouteSample `json:"proxy_routes,omitempty"`
	// RuntimeConfigAppliedETag is the ETag of the gateway runtime-config
	// document this agent has APPLIED -- the acknowledgement that turns "I
	// pushed an override" into "the override is in force". Empty (and
	// omitted) means
	// there is nothing to acknowledge: an agent that has applied no gateway
	// document yet, one whose runtime_manager negotiation is currently
	// inactive, or a FILE-mode agent, which discards the gateway's document
	// outright and therefore has none of the gateway's to acknowledge.
	//
	// A TOP-LEVEL field, beside AgentVersion, not a member of the Runtimes
	// entries below, for two reasons. It is a property of the DOCUMENT, of
	// which there is exactly one, not of any single spec. And Runtimes is
	// omitted entirely when the applied document carries no specs -- which
	// is a perfectly legitimate desired state whose application a gateway
	// may well be waiting to hear about, so a nested field would vanish in
	// one of the cases it exists for.
	//
	// Declared as the agent.Features entry "runtime_config_ack" so a
	// gateway knows whether an acknowledgement will ever arrive: an older
	// agent simply never sends this field, and a consumer must fall back
	// rather than wait forever.
	//
	// WHAT IT DOES NOT SAY, because the difference is load-bearing: it
	// means "this document is my desired state and every reconciliation
	// decision it implies is committed", NOT "every process it stops has
	// exited". A drain's SIGTERM/grace/kill sequence is asynchronous; the
	// per-spec Runtimes[].State below is what reports how far it got. What
	// the acknowledgement does add is that no force_stopped spec can be
	// (re)started afterwards -- the agent's admission refuses one outright
	// -- so an absent process observed AFTER this ETag names the document
	// means isolation, whereas the same observation before it means
	// nothing.
	RuntimeConfigAppliedETag string `json:"runtime_config_applied_etag,omitempty"`
	// Runtimes reports the live state of every agent-managed model process
	// (agent-runtime-manager design spec §7/§9), populated by collectOnce
	// only when internal/agent's runtime driver is non-nil -- i.e. only when
	// the runtime_manager feature is active for THIS agent<->gateway pair.
	// omitempty: nil (the Go zero value) for every agent that never
	// negotiated the feature, so this field is a pure addition -- byte-
	// neutral for every pre-existing agent's telemetry shape, exactly like
	// ProxyRoutes above.
	Runtimes []RuntimeSample `json:"runtimes,omitempty"`
	// Binaries is the inventory of the agent's allowed runtime binaries with
	// their versions. A pointer so that an empty inventory ("no allowed
	// binaries") still travels as [] while nil means "unchanged since the
	// last sample" and omits the field.
	Binaries *[]BinaryInfo `json:"binaries,omitempty"`
	// Interfaces lists the host's LAN address candidates. A pointer so an
	// empty list still travels as [] while nil means "unchanged" (omitted).
	Interfaces *[]NetInterface `json:"interfaces,omitempty"`
	// Disks reports capacity, free space and I/O counters of the volumes that
	// hold the configured storage/install directories (feature
	// "disk_telemetry"). Absent when no directory is configured.
	Disks []Disk `json:"disks,omitempty"`
	// Storage reports the storage-server capabilities and live state (feature
	// "storage_role"). Absent when no storage directory is configured.
	Storage *StorageCaps `json:"storage,omitempty"`
	// Install reports the copy-target capabilities (feature "storage_target").
	// Absent when no install directory is configured.
	Install *InstallCaps `json:"install,omitempty"`
	// StorageInventory is the on-disk inventory per storage package. A pointer
	// so that "none" still travels as [] while nil means "unchanged since the
	// last delivery" and omits the field (the Binaries convention).
	StorageInventory *[]StoragePackageInventory `json:"storage_inventory,omitempty"`
	// InstalledPackages lists the packages this agent installed through
	// verified copy jobs (its install ledger's committed records). A pointer
	// with the Binaries convention: nil means "unchanged since the last
	// delivery" and omits the field, an empty list travels as []. It is sent
	// when the ledger changes and again after a reconnect.
	InstalledPackages *[]InstalledPackage `json:"installed_packages,omitempty"`
	// Mirror reports the storage-side mirror: its source types, local
	// limits, tools and per-source usage (feature "mirror_serve"). Absent
	// while mirror_dir is not configured.
	Mirror *MirrorCaps `json:"mirror,omitempty"`
	// MirrorClient reports the AI-server side of the mirror: the forwarder,
	// per-source routing state, the generated client config and the system
	// setup (feature "mirror_client"). Absent while mirror_client is off.
	MirrorClient *MirrorClientCaps `json:"mirror_client,omitempty"`
}

// InstalledPackage is one committed install-ledger record: the package's
// coordinates, its digest (pkgfmt.PackageDigest over the gateway manifest),
// the absolute final directory, and the number and summed size of its
// installed files.
type InstalledPackage struct {
	JobID       string    `json:"job_id"`
	PackageID   string    `json:"package_id"`
	Kind        string    `json:"kind"`
	Category    string    `json:"category,omitempty"`
	Name        string    `json:"name"`
	Version     string    `json:"version,omitempty"`
	Digest      string    `json:"digest"`
	Path        string    `json:"path"`
	Files       int       `json:"files"`
	Bytes       int64     `json:"bytes"`
	InstalledAt time.Time `json:"installed_at"`
	// Target is where the package is installed: "native" for the agent's
	// own host ("wsl:<distro>" for a WSL distro).
	Target string `json:"target,omitempty"`
	// SnapshotDigest is a snapshot package's digest recomputed from the tree
	// on disk by the last re-verification (never copied from the ledger);
	// empty for a package without a snapshot, before its first
	// re-verification, when the tree could not be read as a snapshot, or
	// after a failed check of a WSL package (the distro's install helper
	// recomputes no digest).
	SnapshotDigest string `json:"snapshot_digest,omitempty"`
	// Verification is a snapshot package's last verification result; nil
	// for a package without a snapshot or before its first check.
	Verification *Verification `json:"verification,omitempty"`
}

// Verification is the last verification result of an installed snapshot
// package: State "ok" or "failed", the failure Class ("file missing", "file
// changed", "unexpected file", "link changed" or "verification error"; never
// a path) and the time of the check.
type Verification struct {
	State string    `json:"state"`
	Class string    `json:"class,omitempty"`
	At    time.Time `json:"at"`
}

// StorageCaps describes this agent's storage-server role.
type StorageCaps struct {
	BinariesDir            bool `json:"binaries_dir"`
	ModelsDir              bool `json:"models_dir"`
	ListenPort             int  `json:"listen_port"`
	Listening              bool `json:"listening"`
	TLS                    bool `json:"tls"`
	HFTokenConfigured      bool `json:"hf_token_configured"`
	MaxConcurrentTransfers int  `json:"max_concurrent_transfers"`
	MaxTransferMbps        int  `json:"max_transfer_mbps"`
}

// InstallCaps describes this agent's copy-target role.
type InstallCaps struct {
	BinariesDir            bool `json:"binaries_dir"`
	ModelsDir              bool `json:"models_dir"`
	MaxConcurrentTransfers int  `json:"max_concurrent_transfers"`
	// AllowInstalledBinaries is the effective runtime_allow_installed_binaries
	// opt-in: on AND an install binaries dir configured. Reported so the
	// portal can say whether installed binaries may run here; the gateway can
	// never change it.
	AllowInstalledBinaries bool `json:"allow_installed_binaries"`
	// Platform is this host's package platform (linux-x86_64, linux-aarch64,
	// darwin-arm64 or windows-x86_64), empty when the host is none of them.
	Platform string `json:"platform,omitempty"`
	// AllowScripts is the effective install_allow_scripts opt-in: on, a
	// binaries dir configured, and the agent not running as uid 0 (natively
	// it never runs a script as root; never on Windows).
	AllowScripts bool `json:"allow_scripts,omitempty"`
	// Targets lists where this agent installs copies: first always
	// {target:"native"} with Platform, then one row per configured WSL install
	// root, {target:"wsl:<distro>"} with the platform its helper reported
	// (linux-<arch>), the helper status (ok, missing, version_mismatch,
	// unavailable or stopped), the status of the last check of the running
	// distro (last_status) and the root's total and free bytes from the last
	// ok statfs (kept while it is stopped, absent before the first).
	Targets []InstallTarget `json:"targets,omitempty"`
}

// InstallTarget is one copy target of an agent (InstallCaps.Targets).
type InstallTarget struct {
	Target   string `json:"target"`
	Platform string `json:"platform"`
	Helper   string `json:"helper,omitempty"`
	// LastStatus is a WSL target's helper status at the last check that
	// reached its running distro (absent before one, and for native). A
	// stopped target whose last_status is ok had a working helper when it
	// last ran, so a copy into it may start the distro.
	LastStatus string `json:"last_status,omitempty"`
	// AllowScripts is, for a WSL target, whether a scripted package may be
	// copied there: install_allow_scripts is on and runtime_wsl_user is not
	// refused (never root). Absent (false) for native, whose value is
	// InstallCaps.AllowScripts.
	AllowScripts bool    `json:"allow_scripts,omitempty"`
	TotalBytes   *uint64 `json:"total_bytes,omitempty"`
	FreeBytes    *uint64 `json:"free_bytes,omitempty"`
}

// MirrorField describes one config or target field of a mirror source type,
// so the gateway can validate it and the portal can render a form for it.
// Kind is string, url, host_list, enum or pattern; Enum lists the values of
// an enum field and Pattern is the regular expression of a pattern field.
type MirrorField struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Required bool     `json:"required"`
	Enum     []string `json:"enum,omitempty"`
	Pattern  string   `json:"pattern,omitempty"`
	Default  string   `json:"default,omitempty"`
}

// MirrorPreset is a ready-made source of a type: its config values and
// redirect hosts. Sources sharing a VariantGroup compete (a profile holds at
// most one of them).
type MirrorPreset struct {
	Name          string            `json:"name"`
	Config        map[string]string `json:"config"`
	RedirectHosts []string          `json:"redirect_hosts"`
	VariantGroup  string            `json:"variant_group,omitempty"`
}

// MirrorType is the descriptor a mirror adapter reports for its source type.
// Tool is the key of the prefill tool the type needs ("" = the agent fetches
// prefill entries itself).
type MirrorType struct {
	Type           string         `json:"type"`
	AdapterVersion int            `json:"adapter_version"`
	Tool           string         `json:"tool,omitempty"`
	ConfigFields   []MirrorField  `json:"config_fields"`
	TargetFields   []MirrorField  `json:"target_fields"`
	Presets        []MirrorPreset `json:"presets"`
	// Primary marks the type whose single source the setup of a target can
	// point at (the package index); Unverified marks a type that may serve
	// content without a published hash (its sources get AllowUnverified).
	Primary    bool `json:"primary,omitempty"`
	Unverified bool `json:"unverified,omitempty"`
	// OwnPort marks a type whose sources are served on a listener of their
	// own (a registry client addresses a host and port, not a path prefix).
	OwnPort bool `json:"own_port,omitempty"`
}

// MirrorCaps describes this agent's storage-side mirror. Types are the
// descriptors of the source types it can serve; Internet is the local
// mirror_allow_internet switch and MaxBytes the local mirror_max_bytes cap
// (0 = none); Tools says per prefill tool key ("uv") whether it is usable;
// Usage is the store's use per source; Listening is whether the storage
// listener serving the mirror is up; UsedBytes is the store's total, each
// blob counted once (what the cap applies to; the per-source Usage counts a
// blob shared by two sources twice); SpaceExhausted is whether the store
// refused a new file for lack of space and no room was made since (the
// portal's "store full" signal).
type MirrorCaps struct {
	Types          []MirrorType        `json:"types"`
	Internet       bool                `json:"internet"`
	MaxBytes       int64               `json:"max_bytes"`
	Tools          map[string]bool     `json:"tools"`
	Usage          []MirrorSourceUsage `json:"usage"`
	Listening      bool                `json:"listening"`
	UsedBytes      int64               `json:"used_bytes"`
	SpaceExhausted bool                `json:"space_exhausted"`
}

// MirrorSourceUsage is the store's use by one source: its entries, their
// bytes, and the part of those bytes a prefill run stored.
type MirrorSourceUsage struct {
	Source       string `json:"source"`
	Entries      int    `json:"entries"`
	Bytes        int64  `json:"bytes"`
	PrefillBytes int64  `json:"prefill_bytes"`
}

// MirrorClientCaps describes this agent's mirror client: the forwarder's
// Port and whether it is Listening, whether it also listens for containers
// (ContainerAccess) and on which bridge address, whether a read key is held
// (KeyHeld; never the key), and the per-source, per-target config and
// per-target setup state. ContainerEnv is the environment a container on the
// Docker bridge passes to use the mirror: the host's (clientcfg.Env) with the
// bridge address; nil without container access or a bridge listener.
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
	// OCIBasePort is the configured first port of the per-source OCI
	// listeners.
	OCIBasePort int `json:"oci_base_port,omitempty"`
}

// MirrorSourceStatus is the forwarder's view of one source: State ok,
// degraded or down, and the server it currently routes to.
type MirrorSourceStatus struct {
	Name           string `json:"name"`
	State          string `json:"state"`
	ActiveServerID string `json:"active_server_id,omitempty"`
	// Port is the source's own listener port (an oci source with a usable
	// one); Code is "mirror.port_unavailable" while that port cannot serve.
	Port int    `json:"port,omitempty"`
	Code string `json:"code,omitempty"`
}

// MirrorConfigStatus is the generated user-level client config of one
// target ("native" or "wsl:<distro>"): State current, user_owned,
// helper_outdated, pending or failed, and each file's state.
type MirrorConfigStatus struct {
	Target string             `json:"target"`
	State  string             `json:"state"`
	Files  []MirrorConfigFile `json:"files"`
}

// MirrorConfigFile is one generated config file (by name, never its path):
// State written, unchanged, user_owned or removed.
type MirrorConfigFile struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

// MirrorSetupStatus is the system-level setup (mirror-setup) of one target:
// the setup Binary, State absent, current, outdated or unknown, and the
// recorded port and options.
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

// StoragePackageInventory lists the files of one package found on disk.
type StoragePackageInventory struct {
	PackageID string                 `json:"package_id"`
	Files     []StorageFileInventory `json:"files"`
}

// StorageFileInventory is one file's relative path and size (-1 = missing).
type StorageFileInventory struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
}

// DiskDir is one configured storage/install directory: its wire Kind and the
// absolute Path. The path stays on the host; only Kind travels in a Disk.
type DiskDir struct {
	Kind string
	Path string
}

// Disk kinds, the vocabulary of Disk.Dirs.
const (
	DiskKindStorageBinaries = "storage_binaries"
	DiskKindStorageModels   = "storage_models"
	DiskKindInstallBinaries = "install_binaries"
	DiskKindInstallModels   = "install_models"
	DiskKindStorageMirror   = "storage_mirror"
)

// Disk is one volume holding at least one configured directory. Dirs lists
// the kinds on it, never their paths. ReadBytes/WriteBytes are cumulative
// byte counters of the volume's device (the consumer derives rates); nil when
// the device is unknown.
type Disk struct {
	Volume     string   `json:"volume"`
	Dirs       []string `json:"dirs"`
	TotalBytes uint64   `json:"total_bytes"`
	FreeBytes  uint64   `json:"free_bytes"`
	ReadBytes  *uint64  `json:"read_bytes,omitempty"`
	WriteBytes *uint64  `json:"write_bytes,omitempty"`
}

// NetInterface is one LAN address candidate on the host. The raw MAC never
// appears: ID is a keyed digest when the agent has a key, else the name.
type NetInterface struct {
	ID        string   `json:"id"`
	IDKind    string   `json:"id_kind"` // "keyed" | "name"
	Name      string   `json:"name"`
	IPv4      []string `json:"ipv4"` // sorted; primary first
	Virtual   bool     `json:"virtual"`
	Preferred bool     `json:"preferred"` // exactly one or none per list
}

// RuntimeGPUSample is one GPU's measured VRAM usage for a managed process,
// as attributed by the agent's own measurer (e.g. nvidia-smi
// --query-compute-apps, exact because the agent knows its own child's PID --
// design spec §5). There is no "estimate" field here: an unmeasured GPU is
// simply absent from RuntimeSample.GPUs, and the gateway keeps the
// operator-entered estimate it already has.
type RuntimeGPUSample struct {
	// Vendor is the GPU's vendor (nvidia, amd, apple); it disambiguates
	// indices that collide across vendors on a mixed host. Empty on legacy
	// samples.
	Vendor         string `json:"vendor,omitempty"`
	Index          int    `json:"index"`
	VRAMMeasuredMB int    `json:"vram_measured_mb"`
}

// RuntimeErrorSample mirrors runtime.LastError for the wire: the most
// recent failed start or crash for a spec, cleared only by that spec's next
// successful start (design spec §7), never merely by a state change.
type RuntimeErrorSample struct {
	Message    string    `json:"message"`
	At         time.Time `json:"at"`
	ExitCode   int       `json:"exit_code"`
	Failures   int       `json:"failures"`
	StderrTail string    `json:"stderr_tail,omitempty"`
	// Code is a stable machine-readable error code for lifecycle failures the
	// gateway maps to a specific operator message (for example
	// runtime.device_backend_mismatch); omitted for a plain failure.
	Code string `json:"code,omitempty"`
	// LogFileTails is the end of each declared log file of the failed
	// generation (runtime.LastError.LogFileTails, #430 §9): at most four
	// entries of at most 2 KiB each, already masked; omitted when there is
	// none, which is all an agent without runtime_log_files ever sends. The
	// gateway keeps it in RAM only, like StderrTail.
	LogFileTails []LogFileTailSample `json:"log_file_tails,omitempty"`
}

// LogFileTailSample mirrors runtime.LogFileTail for the wire: a declared log
// file's name and the end of its text.
type LogFileTailSample struct {
	Name string `json:"name"`
	Tail string `json:"tail"`
}

// RuntimeRPCSample is an rpc_server member's live state: which head holds it
// and since when, the end of an armed reservation, the protocol version and
// device count it announced, whether it listens somewhere other than where the
// head dials it, peers that connected without being allowed, the size of its
// on-disk tensor cache, and whether it stopped making progress.
type RuntimeRPCSample struct {
	HeldBy        string                `json:"held_by,omitempty"`
	HeldSince     time.Time             `json:"held_since,omitzero"`
	ReservedUntil time.Time             `json:"reserved_until,omitzero"`
	Protocol      string                `json:"protocol,omitempty"`
	DeviceCount   int                   `json:"device_count"`
	BindMismatch  bool                  `json:"bind_mismatch"`
	Breaches      []RuntimeBreachSample `json:"breaches,omitempty"`
	CacheMB       int                   `json:"cache_mb"`
	Stalled       bool                  `json:"stalled"`
}

// RuntimeBreachSample is one peer that connected to a member without being on
// its allowlist.
type RuntimeBreachSample struct {
	Peer string    `json:"peer"`
	At   time.Time `json:"at"`
}

// RuntimeClusterSample is a head's launch facts: the endpoint addresses it was
// started against.
type RuntimeClusterSample struct {
	Launched []string `json:"launched"`
}

// RuntimeSample is one managed process's current visible-lifecycle state
// (design spec §7): one row per instance of an agent-managed launch spec
// (#340) -- so SpecID alone does not identify a row of a replicable spec --
// and, for a spec that never replicates, its one row as ever. Most fields
// mirror runtime.Status field-for-field
// for the wire, but ContextSize, ActiveRequests, and QueueDepth are the
// exception: they are NOT copied from any Status lifecycle field. Instead
// the agent's collectOnce (internal/agent) fills them itself, per running
// child, by probing that child's own HTTP endpoints directly -- base URL
// from Status.Port, paths from Status's Type/MetricsPath/ContextProbePath
// probe-config trio (Task 9). ContextSize is probed once per child lifetime
// and cached; ActiveRequests/QueueDepth are scraped fresh every cycle. GPUs
// carries ONLY the GPUs this measurement cycle actually measured (omitempty:
// nil, not an empty array, when nothing was measured this cycle -- e.g. no
// measurer installed, or the spec is not yet running).
type RuntimeSample struct {
	SpecID string `json:"spec_id"`
	// Model is the row's instance address (runtime.Status.Model): the spec's
	// upstream model for instance 0, "m#k" for instance k.
	Model string `json:"model"`
	// Instance is the row's instance index within its spec (#340), 0 for a
	// spec that never replicates; with SpecID it identifies the row. Always on
	// the wire, 0 included.
	Instance int `json:"instance"`
	// StartupMS is the process's measured cold start: milliseconds from exec to
	// its first passing health probe on its last successful start (#340,
	// runtime.Status.StartupMS), for every spec, replicable or not. 0 means
	// unknown and is omitted.
	StartupMS      int       `json:"startup_ms,omitempty"`
	State          string    `json:"state"`
	Since          time.Time `json:"since"`
	PID            int       `json:"pid,omitempty"`
	Port           int       `json:"port,omitempty"`
	InFlight       int       `json:"in_flight"`
	Restarts       int       `json:"restarts"`
	ContextSize    int       `json:"context_size"`
	ActiveRequests int       `json:"active_requests"`
	QueueDepth     int       `json:"queue_depth"`
	MetricsProbe   string    `json:"metrics_probe"`
	ContextProbe   string    `json:"context_probe"`
	// LiveProgressSupport is the live-progress-capability verdict (issue #51,
	// task 4): "supported", "unsupported", or "" (unknown -- not yet
	// determined, or the child's /props endpoint never yielded a llama.cpp
	// /props document). Filled by the agent's probeRuntimeChildProps
	// (internal/agent), independently of ContextProbe/ContextSize above -- a
	// successful context probe never implies this was determined, and vice
	// versa. Additive and byte-neutral: an older agent simply never
	// populates it, and "" already means unknown to every consumer.
	LiveProgressSupport string `json:"live_progress_support"`
	// RuntimeAPIVersion is the top-level api_version of a vllm_sr child's
	// /v1/models body, read by the same context probe that yields ContextSize
	// (ADR-099). Set for vllm_sr children only and omitted when unknown; the
	// agent records it and never judges it -- the gateway does.
	RuntimeAPIVersion string `json:"runtime_api_version,omitempty"`
	// Capabilities is the auto-detected capability verdict set from the same
	// document that yields LiveProgressSupport above (#49-2): /props, or
	// /api/show for an ollama child (#54), or /sdcpp/v1/capabilities for a
	// stable_diffusion_cpp child (#154). A POINTER with omitempty,
	// deliberately: nil means "nothing to say this cycle" -- an agent that
	// predates capability detection, a child that is not running, a probe
	// with no conclusive answer yet, or (since 0.7.4) a stable_diffusion_cpp
	// child whose verdict the agent does not send because the gateway does
	// not declare capability_source_sdcpp -- and is distinct from "detected,
	// nothing determined" (a non-nil Capabilities with an empty Verdicts), a
	// distinction the string fields above cannot make for themselves. See
	// Capabilities' own doc comment below for the full reasoning, including
	// why Verdicts is a keyed list rather than a map.
	Capabilities *Capabilities `json:"capabilities,omitempty"`
	// ImageOptions is the image-generation options a stable_diffusion_cpp
	// child's capability document states: the sampler/scheduler names and
	// output formats the loaded model accepts, the size and batch limits, and
	// the server's own defaults. It does not fit Capabilities' keyed verdict
	// list (those are yes/no answers), so it is a field of its own, filled by
	// the same probeRuntimeChildProps pass from the same document and behind
	// the same capability_source_sdcpp gate as the image verdict. A POINTER
	// with omitempty: nil means "nothing to say" -- every runtime that is not
	// a stable_diffusion_cpp child, a child whose capability document could
	// not be read (a 404, a non-JSON body, not yet probed conclusively), or a
	// gateway that does not declare the sdcpp source -- and is byte-neutral
	// for every pre-existing agent's telemetry shape; non-nil with zero values
	// means "the document was read and states no options".
	ImageOptions *RuntimeImageOptions `json:"image_options,omitempty"`
	GPUs         []RuntimeGPUSample   `json:"gpus,omitempty"`
	// RAMMeasuredMB is this row's current process's resident host RAM in MB,
	// as the agent's own RAM measurer last observed it (RSS off Windows, the
	// private working set on it). A per-row scalar beside GPUs, not inside
	// it: RAM has no per-GPU axis, and one process backs one row -- one
	// instance of a spec (#340), which for a spec that never replicates is the
	// spec itself. 0 means
	// UNKNOWN -- never measured, no measurer on this host, or the process has
	// exited -- and is never "needs no RAM", which is why it is omitempty: an
	// unmeasured spec, and every agent that predates the field, sends no key at
	// all and stays byte-neutral for the gateway's decoder. Declared by the
	// runtime_ram_measurement feature; Status.MeasuredRAMMB is its source.
	RAMMeasuredMB int                 `json:"ram_measured_mb,omitempty"`
	LastError     *RuntimeErrorSample `json:"last_error,omitempty"`
	// Kind is the spec's kind: "rpc_server" for a cluster member, omitted for a
	// model. RPC is a member's live state, Cluster a head's launch facts, and
	// AdmissionBlockedBy names, on a waiting spec, the held member that blocks
	// it. All are absent for a model that is none of those, so an agent without
	// the cluster feature stays byte-neutral.
	Kind               string                `json:"kind,omitempty"`
	RPC                *RuntimeRPCSample     `json:"rpc,omitempty"`
	Cluster            *RuntimeClusterSample `json:"cluster,omitempty"`
	AdmissionBlockedBy string                `json:"admission_blocked_by,omitempty"`
}

// RuntimeImageOptions is one stable_diffusion_cpp child's image-generation
// options, as the agent decoded them from its /sdcpp/v1/capabilities document
// (the wire twin of collector.SdcppImageOptions). The gateway decodes it with
// a mirror DTO in another Go module, so EVERY field below, nested ones
// included, carries an explicit snake_case json tag: the keys are the whole
// contract, and TestRuntimeImageOptionsWireShape pins them. Samplers,
// Schedulers and the output formats are opaque strings, passed through as the
// server spells them. A numeric zero (or "") means "unknown" -- the document
// stated no such limit or default -- and an empty list means "the server named
// none", so the lists are omitempty; the server's own ClipSkip and Seed
// defaults are -1 ("model default" and "random") and are carried as such.
type RuntimeImageOptions struct {
	Samplers      []string             `json:"samplers,omitempty"`
	Schedulers    []string             `json:"schedulers,omitempty"`
	OutputFormats []string             `json:"output_formats,omitempty"`
	Limits        RuntimeImageLimits   `json:"limits"`
	Defaults      RuntimeImageDefaults `json:"defaults"`
}

// RuntimeImageLimits are the size and batch bounds the server states. 0 = unknown.
type RuntimeImageLimits struct {
	MinWidth      int `json:"min_width"`
	MaxWidth      int `json:"max_width"`
	MinHeight     int `json:"min_height"`
	MaxHeight     int `json:"max_height"`
	MaxBatchCount int `json:"max_batch_count"`
}

// RuntimeImageDefaults are the values the server applies when a request names
// none. 0 (or "") = unknown.
type RuntimeImageDefaults struct {
	Sampler        string  `json:"sampler"`
	Scheduler      string  `json:"scheduler"`
	OutputFormat   string  `json:"output_format"`
	NegativePrompt string  `json:"negative_prompt"`
	Steps          int     `json:"steps"`
	ClipSkip       int     `json:"clip_skip"`
	Seed           int     `json:"seed"`
	Width          int     `json:"width"`
	Height         int     `json:"height"`
	CFG            float64 `json:"cfg"`
}

// Capabilities is one managed child's auto-detected capability set (#49-2).
//
// A POINTER on RuntimeSample, and that is load-bearing: nil means "nothing
// to say this cycle" (an agent that predates capability detection, a child
// that is not running, a probe with no conclusive answer yet, or a
// stable_diffusion_cpp child whose verdict the gateway's feature set does
// not let the agent send), while non-nil with an empty Verdicts means
// "detection ran and determined nothing" — which is exactly what an
// api-key-protected child reports, since a 401/403 is a CONCLUSIVE refusal.
// A bare map with omitempty could not carry that distinction: an empty map
// marshals away and the two cases collapse.
//
// Verdicts is a keyed LIST rather than a map because that is this file's own
// idiom — Net, GPUs and ProxyRoutes are all keyed lists, there is no map on
// this wire — and because Normalize can force a slice non-nil so it never
// marshals as null.
//
// The vocabulary is OPEN: a name this binary has never heard of is carried
// through unchanged rather than dropped, the same forward-compatibility rule
// the declared-feature list already follows.
//
// Named plainly (not "SampleCapabilities") to avoid the package/type-name
// stutter revive flags -- mirroring the RuntimeSample.Host *Host precedent
// above, and the collector package's own bare Capabilities type this one's
// entries are derived from (agent.go's capabilitiesSample).
type Capabilities struct {
	Verdicts []CapabilityVerdict `json:"verdicts"`
	// Source names the PROBE that produced this verdict set -- one of the
	// CapabilitySource* constants below -- so the gateway ATTRIBUTES the
	// capability rows it writes to the probe that actually ran instead of
	// re-deriving the provenance from the spec type it pushed itself (#54).
	// The agent knows which endpoint it read; the gateway cannot, and a
	// second copy of that branch condition in a second module is exactly
	// the drift this field exists to avoid. What is at stake is not
	// cosmetic: the source is the operator-visible provenance column and
	// the input to the store's precedence rank, so an Ollama-declared
	// verdict stamped "llama_cpp_props" is a false attribution on the one
	// column that exists to say who said this.
	//
	// On the WRAPPER, not on each CapabilityVerdict: one probe reads ONE
	// document and every verdict in the set is derived from those same
	// bytes, so one source describes the whole set. A per-verdict source
	// could express a mixed-provenance set no probe can produce.
	//
	// omitempty, and it CANNOT collapse the nil-vs-non-nil-but-empty
	// distinction RuntimeSample.Capabilities' pointer exists for: Verdicts
	// carries no omitempty and Normalize forces it non-nil, so a non-nil
	// Capabilities always marshals as at least {"verdicts":[]} ("detection
	// ran, determined nothing") while a nil pointer omits the key entirely
	// ("nothing to report": an agent predating capability detection, a child
	// not yet probed conclusively, or a withheld sdcpp_capabilities report).
	// Only making Source the
	// sole field, or giving Verdicts an omitempty of its own, could merge
	// those two facts.
	//
	// Normalize deliberately does NOTHING to this field. Its rules exist to
	// stop a nil SLICE marshalling as JSON null, which a string cannot do;
	// and defaulting an empty Source to a probe name here would destroy the
	// one fact an empty Source carries -- "the producer never reported a
	// source" -- which is precisely the cue the gateway's own documented
	// default reads.
	//
	// The vocabulary is CLOSED, unlike the capability NAMES above: the
	// gateway accepts only the sources a probe may legitimately claim and
	// drops the rows otherwise (see the gateway's rowSource), because a
	// fabricated provenance is worse than no row at all. A future probe
	// therefore adds its constant on BOTH sides.
	Source string `json:"source,omitempty"`
}

// CapabilityVerdict is one capability's answer: Verdict is "yes" or "no" and
// nothing else — an undetermined capability has NO entry, mirroring the
// gateway's row-absence-means-unknown model.
type CapabilityVerdict struct {
	Name    string `json:"name"`
	Verdict string `json:"verdict"`
}

// Capability verdict SOURCES: the closed vocabulary Capabilities.Source
// draws from, one name per probe the agent can run. Mirrors the gateway's
// routing.CapabilitySource* constants of the same names byte-for-byte --
// the two modules cannot share code, so the STRINGS are the contract, and a
// rename on one side silently voids every row the other side would have
// written. Their gateway-side doc carries the precedence rank these names
// feed; nothing here ranks anything.
const (
	// CapabilitySourceLlamaCppProps is a GET of a llama.cpp /props document
	// (collector.ProbePropsVerdicts) -- every spec type except "ollama",
	// "stable_diffusion_cpp" and "audio_cpp", "custom" included, since
	// "custom" is the type-detection fallback.
	CapabilitySourceLlamaCppProps = "llama_cpp_props"
	// CapabilitySourceOllamaAPIShow is a POST of Ollama's /api/show
	// (collector.ProbeOllamaVerdicts): what Ollama DECLARES about a model,
	// a different document answering the same question.
	CapabilitySourceOllamaAPIShow = "ollama_api_show"
	// CapabilitySourceSdcppCapabilities is a GET of stable-diffusion.cpp's
	// /sdcpp/v1/capabilities, whose supported_modes list is exhaustive: it
	// answers the image capability in both directions and nothing else.
	// Identical to the gateway's routing.CapabilitySourceSdcppCapabilities.
	CapabilitySourceSdcppCapabilities = "sdcpp_capabilities"
	// CapabilitySourceAudioCppModels is a GET of audio.cpp's /v1/models
	// (collector.ProbeAudioCppVerdicts), where each listed model's task names
	// what it does: it answers the speech and transcription capabilities in
	// both directions, for an asr model the transcription_streaming one
	// from its mode, and for a speech model the speech_clone refinement from the
	// task (clone -> yes, tts -> no) and the speech_streaming one from its mode,
	// and nothing else. Identical to the gateway's
	// routing.CapabilitySourceAudioCppModels.
	CapabilitySourceAudioCppModels = "audiocpp_models"
)

// ProxyRouteSample is one TLS-proxy route's observed state, mirroring
// proxy.RouteStatus (Listen, TLSActive, State) for the wire. Carries no
// certificate material or upstream address -- just the listen port, whether
// TLS is currently active on it, and (State) why, when it is not. State is
// omitempty so a zero-value (unset) State -- e.g. a report built against a
// proxy.RouteStatus that predates this field -- stays byte-neutral with the
// pre-existing wire shape.
type ProxyRouteSample struct {
	Listen    int    `json:"listen"`
	TLSActive bool   `json:"tls_active"`
	State     string `json:"state,omitempty"`
}

// Host is the host portion of a Sample (CPU/memory/swap/load/network).
type Host struct {
	CPUUtilPct    float64   `json:"cpu_util_pct"`
	CPUCores      []float64 `json:"cpu_cores"` // per-core utilization %, aligned to core index
	MemUsedBytes  int64     `json:"mem_used_bytes"`
	MemTotalBytes int64     `json:"mem_total_bytes"`
	// MemAvailableBytes is the RAM obtainable right now without swapping
	// (gopsutil VirtualMemoryStat.Available: MemAvailable on Linux). It is NOT
	// total minus used -- reclaimable page cache counts as available -- and it
	// is what RAM admission budgets against. 0 means "not measured" (a failed
	// read), never "no RAM free".
	MemAvailableBytes int64   `json:"mem_available_bytes"`
	SwapUsedBytes     int64   `json:"swap_used_bytes"`
	SwapTotalBytes    int64   `json:"swap_total_bytes"`
	Load1             float64 `json:"load1"`
	Load5             float64 `json:"load5"`
	Load15            float64 `json:"load15"`
	Net               []Net   `json:"net"`
	// CPUPowerW / SystemPowerW are best-effort, NULLABLE host-level power draw in
	// watts (CPU package + total system). A nil pointer = "not measured" (omitted
	// from the wire), distinct from a real 0 W. Collected by a PowerCollector; the
	// gateway carries them through as *float64 and persists them.
	CPUPowerW    *float64 `json:"cpu_power_w,omitempty"`
	SystemPowerW *float64 `json:"system_power_w,omitempty"`
	// CPUTempC is the best-effort, NULLABLE CPU package temperature in degrees
	// Celsius. nil = "not measured" (omitted from the wire), distinct from a real
	// 0. Collected by a TempCollector (Linux gopsutil hwmon / Windows LHM); the
	// gateway carries it through as *float64 and persists it.
	CPUTempC *float64 `json:"cpu_temp_c,omitempty"`
}

// Net is one aggregated network-interface counter.
type Net struct {
	Name    string `json:"name"`
	RxBytes int64  `json:"rx_bytes"`
	TxBytes int64  `json:"tx_bytes"`
}

// GPU is one GPU's metrics.
//
// PCIBusID follows DriverVersion's established path exactly: both are
// unchanging identity, not metrics, so both are collected here (this is the
// GPU collectors' own output type), both carry omitempty, and both reach the
// gateway through the static hardware report (CollectHardware -> GPUInfo)
// rather than through the per-second telemetry mirror, which decodes neither.
type GPU struct {
	// Vendor is the collector that found the GPU: nvidia, amd or apple. An
	// index alone is ambiguous on a mixed-vendor host.
	Vendor        string `json:"vendor,omitempty"`
	Index         int    `json:"index"`
	Name          string `json:"name"`
	UUID          string `json:"uuid"`
	DriverVersion string `json:"driver_version,omitempty"`
	// PCIBusID is the card's PCI address, e.g. "00000000:65:00.0". NVIDIA
	// reports it via nvidia-smi pci.bus_id and AMD via rocm-smi --showbus;
	// Apple/ioreg has no such address and must leave it empty rather than
	// inventing an equivalent. It is the cross-API anchor: the VRAM measurers
	// and the Vulkan device mapping join on it to tie one physical card
	// across CUDA/ROCm/Vulkan numbering, and on the 4x/8x identical-card hosts
	// it is the one handle that maps to a physical slot and survives the index
	// renumbering across reboots that expected_uuid/expected_name drift
	// detection exists to catch. It is not itself the GPU's identity (that is
	// vendor plus index).
	PCIBusID      string  `json:"pci_bus_id,omitempty"`
	UtilPct       float64 `json:"util_pct"`
	MemUsedBytes  int64   `json:"mem_used_bytes"`
	MemTotalBytes int64   `json:"mem_total_bytes"`
	TempC         int     `json:"temp_c"`
	VRAMTempC     int     `json:"vram_temp_c"`
	PowerW        float64 `json:"power_w"`
	FanPct        float64 `json:"fan_pct"`
}

// EmptyCapabilities returns the canonical "nothing to report" value for
// Sample.Capabilities: a valid, empty JSON object -- never Go's nil, which
// json.RawMessage would otherwise marshal as the literal `null` (a
// nil-vs-null defect this wire field cannot afford: the gateway parses it
// to negotiate agent feature flags). Normalize substitutes it for an
// absent/empty Capabilities, so every producer of this field agrees on the
// same bytes instead of each keeping its own json.RawMessage(`{}`) literal.
// (internal/agent does NOT fall back to this value for its own capabilities
// blob: mustMarshalCapabilities panics, at package init, and capabilitiesJSON
// then only ever copies the bytes that init produced -- capabilitiesJSON
// itself neither marshals nor panics (fix round 2, G4, correcting this
// parenthesis's attribution). Fix round 1, M4: the reason is NOT
// that "{}" would deactivate runtime_manager gateway-side -- it would not,
// the agent gates on the gateway's declared list and the config poll path
// is not gated at all -- but that "{}" silently costs WebSocket push
// immediacy for portal spec edits and makes the portal's
// feature-mismatch banner blame a current agent for an unrelated silent
// runtime. See mustMarshalCapabilities' comment for the full trace.)
//
// A FUNCTION, not a package-level var: json.RawMessage is a []byte under
// the hood, so a single shared package-level slice would let any future
// caller that ever wrote through a Sample.Capabilities value (e.g. an
// in-place mutation instead of a fresh assignment) corrupt this literal for
// every other Sample in the process. Returning a fresh value on every call
// makes that class of bug impossible rather than merely unlikely.
func EmptyCapabilities() json.RawMessage {
	return json.RawMessage(`{}`)
}

// Normalize fills defaults so the payload always decodes on the gateway:
// non-nil GPUs/Net slices, provider_health/capabilities default to {}.
func (s *Sample) Normalize() {
	if s.GPUs == nil {
		s.GPUs = []GPU{}
	}
	if s.LoadedModels == nil {
		s.LoadedModels = []string{}
	}
	if s.CertCAFingerprints == nil {
		s.CertCAFingerprints = []string{}
	}
	if s.Host != nil && s.Host.Net == nil {
		s.Host.Net = []Net{}
	}
	if s.Host != nil && s.Host.CPUCores == nil {
		s.Host.CPUCores = []float64{}
	}
	if len(s.ProviderHealth) == 0 {
		s.ProviderHealth = json.RawMessage(`{}`)
	}
	if len(s.Capabilities) == 0 {
		s.Capabilities = EmptyCapabilities()
	}
	for i := range s.Disks {
		if s.Disks[i].Dirs == nil {
			s.Disks[i].Dirs = []string{}
		}
	}
	if s.StorageInventory != nil {
		for i := range *s.StorageInventory {
			if (*s.StorageInventory)[i].Files == nil {
				(*s.StorageInventory)[i].Files = []StorageFileInventory{}
			}
		}
	}
	for i := range s.Runtimes {
		if s.Runtimes[i].Capabilities != nil && s.Runtimes[i].Capabilities.Verdicts == nil {
			s.Runtimes[i].Capabilities.Verdicts = []CapabilityVerdict{}
		}
	}
	if m := s.Mirror; m != nil {
		m.Types = orEmpty(m.Types)
		for i := range m.Types {
			t := &m.Types[i]
			t.ConfigFields = orEmpty(t.ConfigFields)
			t.TargetFields = orEmpty(t.TargetFields)
			t.Presets = orEmpty(t.Presets)
			for k := range t.Presets {
				if t.Presets[k].Config == nil {
					t.Presets[k].Config = map[string]string{}
				}
				t.Presets[k].RedirectHosts = orEmpty(t.Presets[k].RedirectHosts)
			}
		}
		if m.Tools == nil {
			m.Tools = map[string]bool{}
		}
		m.Usage = orEmpty(m.Usage)
	}
	if c := s.MirrorClient; c != nil {
		c.Sources = orEmpty(c.Sources)
		c.Config = orEmpty(c.Config)
		for i := range c.Config {
			c.Config[i].Files = orEmpty(c.Config[i].Files)
		}
		c.Setup = orEmpty(c.Setup)
	}
}

// orEmpty returns l, or an empty non-nil slice when l is nil, so it marshals
// as [] rather than null.
func orEmpty[T any](l []T) []T {
	if l == nil {
		return []T{}
	}
	return l
}

// MergeUniqueStrings returns the non-empty strings from groups in stable first-
// seen order. Certificate and gateway-trust reports use it to share the one
// cert_ca_fingerprints wire field without duplicate roots.
func MergeUniqueStrings(groups ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, group := range groups {
		for _, value := range group {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			out = append(out, value)
		}
	}
	return out
}

// BinaryInfo is one entry of the binary inventory.
type BinaryInfo struct {
	Path          string `json:"path"`
	Kind          string `json:"kind"`
	Version       string `json:"version"`
	Build         string `json:"build"`
	Commit        string `json:"commit"`
	VersionSource string `json:"version_source"`
	Allowed       bool   `json:"allowed"`
	// RPCProtocol is the llama.cpp RPC protocol version (X.Y.Z) of the
	// binary's directory: read from an rpc_server's startup banner, shared with
	// the llama_server beside it. Empty when unknown.
	RPCProtocol string `json:"rpc_protocol,omitempty"`
}

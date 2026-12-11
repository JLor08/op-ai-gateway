// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package config loads the ServerAgent configuration from flags, environment
// variables, and an optional JSON config file. Load takes injected args + getenv
// so it never touches the process globals directly (main.go passes os.Args[1:]
// and os.Getenv). Precedence, highest first: command-line flag > environment
// variable > config file > built-in default.
package config

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"op-ai-server-agent/internal/agentkey"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wslentry"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// defaultInterval is the collection cadence when nothing else sets one.
const defaultInterval = 1 * time.Second

// agentMinInterval is the lower bound for the collection cadence. WebSocket transport
// makes a sub-second cadence cheap, but below this the overhead outweighs the benefit,
// so a smaller positive value is clamped up.
const agentMinInterval = 250 * time.Millisecond

// defaultSystemReportInterval is the cadence at which the POST transport re-sends
// the static hardware inventory (self-healing a gateway restart). The WS transport
// re-sends on each reconnect, so this is a backstop there.
const defaultSystemReportInterval = 30 * time.Minute

// minSystemReportInterval is the lower bound for the re-send cadence.
const minSystemReportInterval = time.Minute

// Transport modes.
const (
	// TransportPost is the default: one HTTP POST per sample.
	TransportPost = "post"
	// TransportWebSocket streams samples over one persistent WebSocket connection.
	TransportWebSocket = "websocket"
)

// Certificate installation modes (Phase 2 distribution: the agent fetches its
// own TLS certificate from the gateway and installs it locally).
const (
	// CertModeOff is the default: the agent never contacts the certificate
	// endpoint and never writes certificate files.
	CertModeOff = "off"
	// CertModeFiles installs the certificate as files in CertDir and runs
	// CertReloadCommand after a real change.
	CertModeFiles = "files"
	// CertModeProxy installs the certificate exactly like CertModeFiles AND
	// stands up the agent-side TLS-terminating reverse proxy (see
	// internal/proxy): the agent fetches its route topology from the gateway,
	// merges it with CertProxyRoutes, and serves each route with the installed
	// mesh leaf. Requires CertDir.
	CertModeProxy = "proxy"
)

// certPollFloor is the minimum accepted OP_AGENT_CERT_POLL_INTERVAL. A poll
// cadence measured in seconds against an endpoint that can hand out a private
// key is effectively a self-inflicted denial of service, so anything positive
// but under a minute is clamped up rather than honored or silently dropped.
const certPollFloor = time.Minute

// Proxy route modes for CertProxyRoutesMode: how a locally-configured route is
// merged with the gateway-provided routes on the same listen port (see
// proxy.ResolveRoutes).
const (
	// CertProxyRoutesModeFallback is the default: a local route fills only a
	// listen the gateway did not provide (the gateway wins a shared listen).
	CertProxyRoutesModeFallback = "fallback"
	// CertProxyRoutesModeOverride makes a local route win over a gateway route
	// on the same listen.
	CertProxyRoutesModeOverride = "override"
)

// ProxyRoute is a single agent-side TLS proxy route: an external Listen port
// forwarded to a local Upstream. Consumed by the proxy manager when
// CertMode is CertModeProxy (converted to proxy.Route in main.go).
type ProxyRoute struct {
	Listen   int    `json:"listen"`
	Upstream string `json:"upstream"`
}

// defaultConfigName is the JSON config file looked for next to the binary when
// neither -config nor OP_AGENT_CONFIG points elsewhere.
const defaultConfigName = "server-agent.json"

// Runtime spec sources for RuntimeSource: which document the agent-managed
// model runtime (a later task) treats as authoritative for launch specs.
const (
	// RuntimeSourceGateway is the default: specs come from the gateway's
	// GET /api/agent/v1/runtime-config.
	RuntimeSourceGateway = "gateway"
	// RuntimeSourceFile reads the runtime-config document from
	// RuntimeConfigPath on the local disk instead of the gateway.
	RuntimeSourceFile = "file"
)

// defaultRuntimeCacheName is the runtime process-state cache file looked for
// next to the binary when RuntimeCachePath is not otherwise configured (the
// defaultConfigName precedent).
const defaultRuntimeCacheName = "server-agent-runtime.cache.json"

// defaultConfigFilesDirName is the directory looked for next to the binary
// when ConfigFilesDir is not otherwise configured (the defaultRuntimeCacheName
// precedent). It is the base under which the agent writes the config files an
// agent-managed runtime spec asks for.
const defaultConfigFilesDirName = "server-agent-config-files"

// Config holds the resolved agent settings. The server identity is derived from
// the token by the gateway, so there is no hostname field.
type Config struct {
	// Warnings are human-readable startup warnings Load found (removed
	// settings still present, malformed wsl:// allowlist entries). main logs
	// them once, after the logger is configured.
	Warnings []string

	GatewayURL string        // gateway base URL, e.g. https://gw.example
	Token      string        // per-server agent bearer token
	AgentKey   string        // 64-hex local secret for per-purpose subkeys; never sent to the gateway
	Interval   time.Duration // collection cadence (default 1s)
	// SystemReportInterval is the POST-mode re-send cadence for the static hardware
	// inventory (default 30m, floor 1m).
	SystemReportInterval time.Duration
	MetricsURL           string // optional inference /metrics endpoint to scrape
	// ModelStatusURL is an optional endpoint the agent GETs each cycle to learn
	// which models are currently loaded (e.g. http://127.0.0.1:8080/running for
	// llama-swap, /props for llama.cpp, /v1/models for vLLM). Empty disables it.
	ModelStatusURL string
	// ModelStatusFormat selects how to parse ModelStatusURL: "openai" |
	// "llama_swap" | "llama_cpp" | "litellm" | "" / "auto" (tolerant union of all
	// shapes).
	ModelStatusFormat string
	// LHMURL is an optional LibreHardwareMonitor Remote Web Server /data.json URL the
	// agent GETs each cycle for CPU (and best-effort system) power watts. Empty
	// disables it (the default) — a Windows CPU-watt path after the native
	// (virtiofs) and hostpower sources, and a Linux RAPL fallback.
	LHMURL string
	// PowercapRoot optionally replaces /sys/class/powercap as the RAPL collector's
	// root, e.g. a Proxmox hostpower virtiofs mount that carries this VM's share
	// of the host CPU package power. Read on Linux and Windows (Windows: the
	// virtiofs drive root, e.g. Z:\); ignored on macOS. Empty = the platform
	// default on Linux, off on Windows.
	PowercapRoot string
	// HostpowerURL optionally points the guest at the hostpower HTTP endpoint on
	// the Proxmox host (e.g. http://<host>:9873). Empty disables it.
	HostpowerURL string
	// HostpowerToken is the optional per-VM bearer token for that endpoint
	// (token mode); empty selects MAC mode. A secret: never logged.
	HostpowerToken string
	// HostpowerTLSFingerprint optionally pins the SHA-256 fingerprint of the
	// hostpower endpoint's TLS certificate (normalised to 64 lowercase hex
	// digits; an invalid value is kept trimmed so the collector fails closed).
	// Used with an https:// HostpowerURL. Not a secret.
	HostpowerTLSFingerprint string
	// HelperSocket is the Unix socket of the privileged `server-agent helper`
	// an unprivileged Linux agent reads RAPL counters and memory modules from.
	// Resolved by resolveHelperSocket: Linux defaults to
	// /run/op-agent-helper/agent.sock, "off" in any source and every other OS
	// resolve to "" (helper off).
	HelperSocket string

	// CertMode selects the certificate behavior: CertModeOff (default, never
	// fetch), CertModeFiles (write files + run CertReloadCommand on change), or
	// CertModeProxy (install files AND run the agent-side TLS proxy). An empty
	// value resolves to CertModeOff.
	CertMode string
	// CertDir is the directory certificate files are written into. Required
	// when CertMode is not CertModeOff.
	CertDir string
	// CertReloadCommand is run, via a shell, after a changed certificate is
	// fully and atomically installed. This value comes ONLY from this local
	// config — the gateway can never deliver a command to run. Optional.
	CertReloadCommand string
	// CertPollInterval is how often the agent checks the gateway for a new
	// certificate. Zero means AUTOMATIC: the concrete cadence is derived from
	// Transport (websocket -> 6h, post -> 15m). A configured positive value
	// below certPollFloor (1m) is clamped up.
	CertPollInterval time.Duration
	// CAFile is an optional operator-managed PEM bundle. The agent only reads it.
	CAFile string
	// CACacheFile is an optional public PEM cache managed atomically by the agent.
	CACacheFile string
	// CAPEM is an optional inline bootstrap CA bundle from the generated config.
	CAPEM string

	// CertProxyRoutes lists the agent-side TLS proxy's local routes, merged with
	// the gateway-provided routes per CertProxyRoutesMode when CertMode is
	// CertModeProxy. Ignored for off/files. Nil when the config file omits the key.
	CertProxyRoutes []ProxyRoute
	// CertProxyRoutesMode selects how CertProxyRoutes are applied:
	// CertProxyRoutesModeFallback (default) or CertProxyRoutesModeOverride.
	// An empty value resolves to CertProxyRoutesModeFallback.
	CertProxyRoutesMode string

	TLSInsecure bool // skip TLS certificate verification
	Verbose     bool // -v: emit detailed debug logs to the console
	// Transport selects how samples reach the gateway: "post" (default, one HTTP
	// POST per sample) or "websocket" (one persistent connection).
	Transport string

	// RuntimeSource selects which document the agent-managed model runtime
	// treats as authoritative: RuntimeSourceGateway (default, fetched from
	// the gateway) or RuntimeSourceFile (read from RuntimeConfigPath
	// locally). An empty value resolves to RuntimeSourceGateway.
	RuntimeSource string
	// RuntimeConfigPath is the local runtime-config JSON file path. Required
	// when RuntimeSource is RuntimeSourceFile; ignored otherwise. A relative
	// value is anchored beside the selected config file (the CAFile/
	// CACacheFile precedent), since it names a file whose path is typically
	// written relative to that same config file.
	RuntimeConfigPath string
	// RuntimeAllowedBinaries lists the absolute binary paths the agent's
	// OWN local policy permits launching, regardless of what the gateway
	// asks for -- this is the operator-controlled counterweight to the
	// gateway-supplied launch spec (see internal/runtime.LocalPolicy). This
	// value comes ONLY from this local config; the gateway can never expand
	// what may run here. Nil (unset) means the operator has configured
	// nothing, which LocalPolicy treats as "refuse everything", not
	// "anything goes".
	//
	// An entry of the form wsl://<distro>/<absolute Linux path> allowlists a
	// binary inside a WSL2 distro (the form is checked by Load into Warnings).
	RuntimeAllowedBinaries []string
	// RuntimeAllowedDirs lists permitted work_dir prefixes for the local
	// policy, with the same operator-only provenance as
	// RuntimeAllowedBinaries. Nil (unset) means any work_dir is permitted.
	// wsl://<distro>/<path> entries bound the work_dir of WSL specs in that
	// distro only.
	RuntimeAllowedDirs []string
	// RuntimeAllowedLogDirs lists the directories, besides a spec's own
	// ${CONFIG_DIR}, from which the agent may tail the log_files a runtime
	// spec declares. EMPTY (the default) means ONLY the spec's own
	// ${CONFIG_DIR} -- fail closed. RuntimeAllowedDirs is deliberately not
	// reused: there an empty list means "any work_dir", the opposite of what a
	// file-read allowlist needs. Same operator-only provenance as the other
	// allowlists: it comes ONLY from this local file/env, never from the
	// gateway. Same entry syntax as RuntimeAllowedDirs (a trailing \* or /*
	// is a subtree synonym; wsl://<distro>/<path> entries name a WSL distro).
	RuntimeAllowedLogDirs []string
	// RuntimeAllowBinaryDirs, when true, treats each RuntimeAllowedBinaries
	// entry's PARENT directory as an allowed work_dir prefix WITHOUT the
	// operator listing it in RuntimeAllowedDirs (see
	// internal/runtime.LocalPolicy.AllowBinaryDirs). Same operator-only
	// provenance as the two allowlists: it comes ONLY from this local config.
	// false (the default) leaves work_dir handling exactly as it was. Turning
	// it on while RuntimeAllowedDirs is empty flips work_dir from permissive to
	// restrictive (binary subtrees only), the same flip adding the first
	// RuntimeAllowedDirs entry causes.
	RuntimeAllowBinaryDirs bool
	// RuntimeAllowInstalledBinaries, when true, lets the local policy permit a
	// binary this agent installed through a verified copy job (the install
	// ledger) without listing it in RuntimeAllowedBinaries -- but only while
	// every file of its package still matches the ledger's hashes, checked
	// before every start (internal/runtime.LocalPolicy.InstalledBinaries). It
	// takes effect only together with InstallBinariesDir. Same operator-only
	// provenance as the allowlists (ADR-024): it comes ONLY from this local
	// file or environment, never from the gateway, and has no flag form.
	// false (the default) leaves Permit exactly as it was, including refusing
	// everything on an empty allowlist.
	RuntimeAllowInstalledBinaries bool
	// RuntimeWSLExe is the wsl.exe the agent launches WSL2-hosted model
	// processes through (a spec whose execution.mode is "wsl"). Defaults to
	// defaultWSLExe(): the Store-package location on Windows, empty elsewhere.
	// Empty means "WSL is not configured here", and the local policy then
	// refuses every WSL spec. Same operator-only provenance as the native
	// allowlists: it comes ONLY from this local config, never from the gateway.
	// WHICH binaries, distros and directories a WSL spec may use is not a
	// setting of its own: it is wsl://<distro>/<absolute Linux path> entries in
	// RuntimeAllowedBinaries and RuntimeAllowedDirs.
	RuntimeWSLExe string
	// RuntimeWSLUser is the distro user every WSL process runs as (wsl.exe -u).
	// There is no default and "root" is refused by the local policy: the agent
	// never hands a gateway-supplied argv or env to a root process.
	RuntimeWSLUser string
	// StorageBinariesDir, StorageModelsDir, InstallBinariesDir and
	// InstallModelsDir are optional absolute directories. For now they only
	// drive disk telemetry (DiskDirs); nothing is read or written there.
	// File or environment only, no flag form.
	StorageBinariesDir string
	StorageModelsDir   string
	InstallBinariesDir string
	InstallModelsDir   string
	// InstallAllowScripts is the operator's opt-in for install scripts: a
	// binary package whose op-package.json names one is installed only while
	// it is on, and the script then runs at the package's final path (never
	// as uid 0: the agent refuses scripts while it runs as root). Off (the
	// default) refuses every scripted package. Same operator-only provenance
	// as the runtime allowlists: file or environment only, no flag form.
	InstallAllowScripts bool
	// InstallScriptTimeout bounds one install script's run (default 2h,
	// 1m..24h). File or environment only, no flag form.
	InstallScriptTimeout time.Duration
	// InstallWSLRoots are install roots inside WSL distros, each
	// wsl://<distro>/<absolute Linux path>, at most one per distro; a copy
	// job may target one (spec: copy targets). InstallWSLHelpers name, per
	// root's distro, the install helper there (the Linux build of this
	// agent), in the same form. Validate holds the rules
	// (validateWSLInstall). File or environment only, no flag form.
	InstallWSLRoots   []string
	InstallWSLHelpers []string
	// StorageListen is the bind host of the storage-server listener (empty =
	// derive it like the runtime router: the leaf's SAN, else all
	// interfaces with a warning).
	// StorageListenPort is its TCP port (default 8700). StorageHFTokenEnv
	// names the environment variable holding the Hugging Face token (the
	// token itself is never configured here). StorageHFEndpoint is the
	// Hugging Face base URL. StorageMaxConcurrentTransfers bounds parallel
	// transfers; StorageMaxTransferMbps caps their aggregate rate in Mbit/s
	// (0 = unlimited). File or environment only, no flag form.
	StorageListen                 string
	StorageListenPort             int
	StorageHFTokenEnv             string
	StorageHFEndpoint             string
	StorageMaxConcurrentTransfers int
	StorageMaxTransferMbps        int
	// MirrorDir is the storage mirror's absolute store directory (empty =
	// the server serves no mirror). It needs a storage directory and must
	// not equal or nest with a storage or install directory.
	// MirrorAllowInternet is the local hard switch for upstream fetches: the
	// effective switch is the document's internet AND this one.
	// MirrorMaxBytes caps the store locally (0 = no local cap; the
	// document's retention cap applies too). MirrorToolUV is the absolute
	// path of the uv binary pypi prefill runs (empty = none);
	// MirrorToolAptGet the absolute path of the apt-get binary apt prefill
	// runs (empty = none; usable only on a Debian-family host).
	// MirrorClient is the local opt-in for the mirror client (the
	// forwarder); MirrorClientPort is its port on loopback (and on the
	// docker0 bridge with container access), default 7480, 1024..65535.
	// Operator-only like the storage settings: file or environment only, no
	// flag form.
	MirrorDir           string
	MirrorAllowInternet bool
	MirrorMaxBytes      int64
	MirrorToolUV        string
	MirrorToolAptGet    string
	MirrorClient        bool
	MirrorClientPort    int
	// MirrorClientOCIBasePort is the first port of the per-source OCI
	// listeners (mirror_client_oci_base_port): an oci source whose route
	// carries a port offset listens on 127.0.0.1 (and the bridge) at
	// base+offset. Default 7481, 1024..65535. A source whose port equals
	// MirrorClientPort is reported down (mirror.port_unavailable), not refused
	// at startup.
	MirrorClientOCIBasePort int
	// RuntimeCachePath is where the runtime process-state cache is
	// persisted. Defaults to defaultRuntimeCacheName next to the binary. A
	// relative value from the config file is anchored beside that config
	// file (the CAFile/CACacheFile precedent) rather than the agent's
	// process working directory, which for a service is typically "/".
	RuntimeCachePath string
	// ConfigFilesDir is the base directory under which the agent writes the
	// config files an agent-managed runtime spec's config_files facet asks
	// for. Defaults to defaultConfigFilesDirName next to the binary. Like
	// RuntimeCachePath, a relative value from the config file is anchored
	// beside that config file rather than the agent's process working
	// directory. Operator-owned: it comes ONLY from this local config, never
	// from the gateway.
	ConfigFilesDir string
	// RuntimeRouterBindHost is the operator-controlled bind address for the
	// agent-managed model runtime's router port
	// (docs/architecture/cross-cutting/agent-runtime-manager.md §4.6): an
	// empty string (the default) means "derive a default" -- main.go
	// tries the agent's own mesh identity first (mirroring
	// proxy.DeriveBindHost), then falls back to all interfaces, logging a
	// Warn when it does. Same operator-only provenance as
	// RuntimeAllowedBinaries/RuntimeAllowedDirs: this value comes ONLY from
	// this local config, never from the gateway -- the gateway supplies
	// only the router's PORT (router_listen), never its bind host.
	//
	// WHAT THE EMPTY DEFAULT ACTUALLY RESOLVES TO. "Derive a default" reads
	// as a mild preference; under CertModeProxy it is not one. CertDir is
	// MANDATORY in that mode (see Validate below), so proxy.DeriveBindHost
	// has a directory to read, and as soon as a leaf is installed there the
	// empty default resolves to that leaf's MESH identity -- its first IP
	// SAN, else its first DNS SAN. Not loopback, and not all interfaces.
	// The all-interfaces fallback everything else about this setting warns
	// about is the CertModeOff case (the portal's generated config ships
	// cert_mode "off" with an empty cert_dir); under proxy it is close to
	// unreachable, and the reader who most needs to know that is the one
	// running proxy mode.
	//
	// AND IT IS RESOLVED ONCE, at process start. main.go computes it before
	// constructing the runtime driver and the value is fixed for the
	// lifetime of the process. Two consequences worth knowing: a first boot
	// whose cert_dir has no loadable leaf yet derives "" and therefore binds
	// ALL INTERFACES until the agent is restarted, however many certificates
	// are installed in the meantime; and a renewal that changes the leaf's
	// SAN does not move the router until a restart either.
	//
	// WHAT NO LONGER DEPENDS ON IT. The gateway-published TLS-proxy route
	// for a server_agent application used to be dialled at
	// http://127.0.0.1:<router port>, which this derivation could silently
	// make unreachable. The agent now serves its own router IN PROCESS for
	// exactly that route (proxy.Manager.SetLocalUpstream), so the proxied
	// path no longer depends on this value at all. It still decides where
	// the router LISTENS, which is what an application routed as plain http
	// -- and anything else reaching the router directly -- depends on.
	RuntimeRouterBindHost string
	// RuntimeLogBufferBytes is how much of each managed model process's
	// stdout+stderr this agent keeps in memory so an operator can read it
	// AFTER the fact -- the buffer survives the process, so a crashed model's
	// output is still there when someone opens the log view. 0 (the default)
	// means the built-in default (runtime.DefaultLogBufferBytes, 1 MiB).
	//
	// Same operator-only provenance as RuntimeAllowedBinaries/
	// RuntimeAllowedDirs, and for the same kind of reason: memory on an AI
	// server is the operator's tradeoff to make, and the gateway must not be
	// able to make this host spend more of it.
	//
	// Retained content is kept in RAM only and is never written to disk --
	// it can contain prompt text (see internal/runtime/logs.go).
	RuntimeLogBufferBytes int
	// RuntimeLogBufferTotalBytes caps the SUM of those buffers across every
	// spec, so a server with twenty specs is not twenty times the per-spec
	// number. 0 (the default) means runtime.DefaultLogBufferTotalBytes
	// (16 MiB). It is a hard byte bound over every stream of every spec --
	// process output and each declared log file have a ring of their own --
	// kept by evicting whole unwatched specs, least-recently-written first.
	// It is raised to at least the per-spec size plus four 64 KiB log-file
	// rings, so one spec with all its rings always fits.
	RuntimeLogBufferTotalBytes int
	// VRAMHeadroomMB is how much of each GPU's DETECTED total memory, in MB, the
	// agent keeps out of the VRAM budget it derives for runtime admission. The
	// agent budgets every GPU it can read at that GPU's total memory (so a model
	// that cannot fit the card is refused up front instead of OOMing it); this is
	// the room left over for the driver, a display, or another tenant on the
	// same card. It applies only to that detected value: a per-GPU budget the
	// operator configures through the gateway is used exactly as given. 0 (the
	// default) holds nothing back; a negative value is treated as 0.
	//
	// Env-only (OP_AGENT_VRAM_HEADROOM_MB): no flag and, unlike the settings
	// above, no config-file key -- it is a host-tuning escape hatch, and a file
	// key would have to be mirrored into the generated agent config the gateway
	// and portal hand out. Operator-owned like every runtime setting here; the
	// gateway can never supply it.
	VRAMHeadroomMB int
	// HostRAMReserveMB is how much memory, in MB, the agent keeps out of the
	// host-RAM pool it admits runtime specs against: the pool is the host's LIVE
	// available memory (MemAvailable) plus what the managed processes already
	// hold, minus this reserve, so it is room for the OS, the agent and whatever
	// else shares the machine, and the pool follows what the host has right now
	// rather than a static total. One
	// agent runs per host, so this single knob IS the per-host reserve. Unlike
	// VRAMHeadroomMB it defaults to a conservative non-zero value
	// (DefaultHostRAMReserveMB): an agent that has not been told otherwise must
	// still leave the host's other tenants some room. 0 is a real value (reserve
	// nothing); a negative one is not honoured, since it would inflate the pool
	// past what the host has.
	//
	// Env-only (OP_AGENT_HOST_RAM_RESERVE_MB), for the same reason as
	// VRAMHeadroomMB: a host-tuning escape hatch the gateway can never supply.
	HostRAMReserveMB int
	// WSLRAMReserveMB is how much memory, in MB, the agent keeps out of the WSL2
	// VM's RAM pool when it admits WSL specs against it (the VM has its own
	// memory ceiling, separate from the Windows host's). Same contract as
	// HostRAMReserveMB: default DefaultWSLRAMReserveMB, 0 is a real value, a
	// negative or malformed one is not honoured. Env-only
	// (OP_AGENT_WSL_RAM_RESERVE_MB): a host-tuning knob the gateway never
	// supplies.
	WSLRAMReserveMB int
	// RAMBootstrapGuessMB is the conservative host-RAM footprint, in MB, the agent
	// charges a spec of UNKNOWN RAM demand (ram_mb 0, no measurement yet) on its
	// FIRST start, so that cold start is admitted against the host-RAM pool like
	// any other instead of starting blind. It is replaced by the real measurement
	// within a beat or two on a host that can measure RAM.
	//
	// It errs HIGH on purpose (DefaultRAMBootstrapGuessMB): a first start that
	// under-estimates and then allocates more than the headroom it was admitted
	// into is exactly how a cold start OOMs its neighbours, the one outcome the
	// whole feature exists to prevent. The cost of erring high is only that a new
	// spec's first start waits, or evicts an idle neighbour, on a host too tight
	// for the guess -- never a lost or corrupted running model. A guess larger than
	// the whole pool makes the first start wait until an operator supplies a
	// ram_mb estimate (which is then accounted exactly) or lowers this knob, rather
	// than ever starting blind.
	//
	// 0 turns the knob OFF: an unknown-RAM spec starts unconstrained, exactly as
	// before RAM was an admission axis. Env-only
	// (OP_AGENT_RAM_BOOTSTRAP_GUESS_MB), for the same reason as the two above: a
	// host-tuning escape hatch the gateway can never supply.
	RAMBootstrapGuessMB int
	// EvictionGraceSeconds is how long, in seconds, after a managed model was last
	// used the admission policy keeps it off the eviction victim list: a model
	// used within the window counts as in use, never a victim however hard the
	// pressure, and a start that could only be made room for by evicting one waits
	// instead. It protects a bursty pipeline -- a voice chat leaves its speech
	// models idle between turns -- from a new start that happens to need the room.
	// It stacks on top of the existing never-evict-a-busy-or-pinned-model rules and
	// loosens nothing.
	//
	// 0 turns the window OFF: an idle model is evictable at once, as before the
	// window existed. Env-only (OP_AGENT_EVICTION_GRACE_SECONDS), for the same
	// reason as the three settings above: a host-tuning escape hatch the gateway
	// can never supply, and a file key would have to be mirrored into the generated
	// agent config.
	EvictionGraceSeconds int
}

// DefaultHostRAMReserveMB is the host-RAM reserve, in MB, an agent holds back
// when OP_AGENT_HOST_RAM_RESERVE_MB is unset or unusable.
const DefaultHostRAMReserveMB = 2048

// DefaultWSLRAMReserveMB is the reserve, in MB, an agent holds back from the
// WSL2 VM's RAM pool when OP_AGENT_WSL_RAM_RESERVE_MB is unset or unusable.
// Smaller than the host reserve: the VM hosts only the agent's own models plus
// a minimal init, not a whole operating system's other tenants.
const DefaultWSLRAMReserveMB = 1024

// defaultWSLExe is where the Store-distributed WSL puts wsl.exe on Windows.
// Elsewhere there is no wsl.exe, so the default is empty and the local policy
// refuses WSL specs until an operator configures one explicitly.
func defaultWSLExe() string {
	if runtime.GOOS == "windows" {
		return `C:\Program Files\WSL\wsl.exe`
	}
	return ""
}

// DefaultRAMBootstrapGuessMB is the conservative first-start host-RAM guess, in
// MB, an agent charges a spec of unknown RAM demand when
// OP_AGENT_RAM_BOOTSTRAP_GUESS_MB is unset or unusable. 4 GB is deliberately on
// the high side of a typical model-server process's resident host footprint (the
// safe direction -- see Config.RAMBootstrapGuessMB) while staying under the
// host-RAM pool of any host with a few GB free, so it does not make a legitimate
// small model's first start wait on a modest host.
const DefaultRAMBootstrapGuessMB = 4096

// DefaultEvictionGraceSeconds is the eviction grace window, in seconds, an agent
// applies when OP_AGENT_EVICTION_GRACE_SECONDS is unset or unusable. Thirty
// seconds covers the pause between turns of an interactive pipeline (a voice
// chat's gap between transcribing and speaking) without keeping an abandoned
// model resident for long: it only delays an eviction, never prevents one.
const DefaultEvictionGraceSeconds = 30

// MaxEvictionGraceSeconds bounds OP_AGENT_EVICTION_GRACE_SECONDS at one day. The
// value becomes a time.Duration of nanoseconds, so an unbounded integer would
// overflow it and silently flip a huge grace into a negative one, which means
// "off" -- the opposite of what the operator asked for. A day is already far
// beyond any pause worth protecting, so a larger value is treated like any other
// unusable one.
const MaxEvictionGraceSeconds = 86400

// fileConfig mirrors the JSON config file. All fields are optional; a value set
// by an env var or flag overrides the file. TLSInsecure is a pointer so an
// absent key is distinguishable from an explicit false.
type fileConfig struct {
	GatewayURL              string       `json:"gateway_url"`
	Token                   string       `json:"token"`
	AgentKey                string       `json:"agent_key"`
	Interval                string       `json:"interval"`
	SystemReportInterval    string       `json:"system_report_interval"`
	MetricsURL              string       `json:"metrics_url"`
	ModelStatusURL          string       `json:"model_status_url"`
	ModelStatusFormat       string       `json:"model_status_format"`
	LHMURL                  string       `json:"lhm_url"`
	PowercapRoot            string       `json:"powercap_root"`
	HostpowerURL            string       `json:"hostpower_url"`
	HostpowerToken          string       `json:"hostpower_token"`
	HostpowerTLSFingerprint string       `json:"hostpower_tls_fingerprint"`
	HelperSocket            string       `json:"helper_socket"`
	CertMode                string       `json:"cert_mode"`
	CertDir                 string       `json:"cert_dir"`
	CertReloadCommand       string       `json:"cert_reload_command"`
	CertPollInterval        string       `json:"cert_poll_interval"`
	CAFile                  string       `json:"ca_file"`
	CACacheFile             string       `json:"ca_cache_file"`
	CAPEM                   string       `json:"ca_pem"`
	CertProxyRoutes         []ProxyRoute `json:"cert_proxy_routes"`
	CertProxyRoutesMode     string       `json:"cert_proxy_routes_mode"`
	TLSInsecure             *bool        `json:"tls_insecure"`
	Verbose                 *bool        `json:"verbose"`
	Transport               string       `json:"transport"`

	RuntimeSource          string   `json:"runtime_source"`
	RuntimeConfigPath      string   `json:"runtime_config"`
	RuntimeAllowedBinaries []string `json:"runtime_allowed_binaries"`
	RuntimeAllowedDirs     []string `json:"runtime_allowed_dirs"`
	RuntimeAllowedLogDirs  []string `json:"runtime_allowed_log_dirs"`
	// RuntimeAllowBinaryDirs is a pointer bool (matching TLSInsecure/Verbose)
	// so an absent key is distinguishable from an explicit false -- required by
	// the reflection parity test and resolveBool's env>file precedence.
	RuntimeAllowBinaryDirs *bool `json:"runtime_allow_binary_dirs"`
	// RuntimeAllowInstalledBinaries: a pointer bool for the same reason.
	RuntimeAllowInstalledBinaries *bool `json:"runtime_allow_installed_binaries"`
	// The WSL launcher settings; see the matching Config fields. (The three
	// removed WSL allowlist keys are detected by readConfigFile, not decoded.)
	RuntimeWSLExe      string `json:"runtime_wsl_exe"`
	RuntimeWSLUser     string `json:"runtime_wsl_user"`
	StorageBinariesDir string `json:"storage_binaries_dir"`
	StorageModelsDir   string `json:"storage_models_dir"`
	InstallBinariesDir string `json:"install_binaries_dir"`
	InstallModelsDir   string `json:"install_models_dir"`
	// InstallAllowScripts: a pointer bool so env > file > default works.
	InstallAllowScripts  *bool    `json:"install_allow_scripts"`
	InstallScriptTimeout string   `json:"install_script_timeout"`
	InstallWSLRoots      []string `json:"install_wsl_roots"`
	InstallWSLHelpers    []string `json:"install_wsl_helpers"`
	StorageListen        string   `json:"storage_listen"`
	StorageListenPort    *int     `json:"storage_listen_port"`
	StorageHFTokenEnv    string   `json:"storage_hf_token_env"`
	StorageHFEndpoint    string   `json:"storage_hf_endpoint"`

	StorageMaxConcurrentTransfers *int   `json:"storage_max_concurrent_transfers"`
	StorageMaxTransferMbps        int    `json:"storage_max_transfer_mbps"`
	RuntimeCachePath              string `json:"runtime_cache"`
	ConfigFilesDir                string `json:"config_files_dir"`
	RuntimeRouterBindHost         string `json:"runtime_router_bind"`

	// The mirror settings; see the matching Config fields.
	MirrorDir string `json:"mirror_dir"`
	// MirrorAllowInternet and MirrorClient: pointer bools so env > file >
	// default works; MirrorMaxBytes and MirrorClientPort: pointers so an
	// explicit 0 is told from an absent key.
	MirrorAllowInternet *bool  `json:"mirror_allow_internet"`
	MirrorMaxBytes      *int64 `json:"mirror_max_bytes"`
	MirrorToolUV        string `json:"mirror_tool_uv"`
	MirrorToolAptGet    string `json:"mirror_tool_apt_get"`
	MirrorClient        *bool  `json:"mirror_client"`
	MirrorClientPort    *int   `json:"mirror_client_port"`

	MirrorClientOCIBasePort *int `json:"mirror_client_oci_base_port"`

	RuntimeLogBufferBytes      int `json:"runtime_log_buffer_bytes"`
	RuntimeLogBufferTotalBytes int `json:"runtime_log_buffer_total_bytes"`
}

// executable is os.Executable, indirected so tests can control the
// next-to-binary default config path.
var executable = os.Executable

// Load resolves the configuration from args, getenv, and an optional JSON file.
// Precedence per field: flag (if explicitly passed) > env var > config file >
// default. It returns a validated Config or an error.
func Load(args []string, getenv func(string) string) (Config, error) {
	fs := flag.NewFlagSet("server-agent", flag.ContinueOnError)
	// All flag defaults are empty/zero: the env/file/default fallbacks are applied
	// AFTER Parse using fs.Visit to tell an explicit flag from an untouched one.
	// This also keeps the bearer token out of the flag DefValue (Go prints
	// defaults in -h/usage output → a non-empty default would leak the token).
	gatewayURL := fs.String("gateway-url", "", "gateway base URL (env OP_AGENT_GATEWAY_URL / config gateway_url)")
	token := fs.String("token", "", "per-server agent bearer token (env OP_AGENT_TOKEN / config token)")
	metricsURL := fs.String("metrics-url", "", "optional inference /metrics URL to scrape (env OP_AGENT_METRICS_URL / config metrics_url)")
	modelStatusURL := fs.String("model-status-url", "", "optional model-status URL to poll for loaded models (env OP_AGENT_MODEL_STATUS_URL / config model_status_url)")
	modelStatusFormat := fs.String("model-status-format", "", "model-status response format: openai|llama_swap|llama_cpp|litellm|auto (env OP_AGENT_MODEL_STATUS_FORMAT / config model_status_format)")
	powercapRoot := fs.String("powercap-root", "", "optional powercap root for CPU power, e.g. a Proxmox hostpower virtiofs mount (Windows: the virtiofs drive root) (env OP_AGENT_POWERCAP_ROOT / config powercap_root); read on Linux and Windows, ignored on macOS")
	hostpowerURL := fs.String("hostpower-url", "", "optional hostpower HTTP endpoint on the Proxmox host, e.g. http://<host>:9873 (env OP_AGENT_HOSTPOWER_URL / config hostpower_url)")
	hostpowerTLSFingerprint := fs.String("hostpower-tls-fingerprint", "", "optional SHA-256 fingerprint of the hostpower TLS certificate for an https:// hostpower URL (64 hex digits, ':' allowed; env OP_AGENT_HOSTPOWER_TLS_FINGERPRINT / config hostpower_tls_fingerprint)")
	hostpowerToken := fs.String("hostpower-token", "", "optional per-VM token for the hostpower HTTP endpoint (secret; env OP_AGENT_HOSTPOWER_TOKEN / config hostpower_token)")
	helperSocket := fs.String("helper-socket", "", "Unix socket of the privileged server-agent helper; Linux only, default "+defaultHelperSocket+", \"off\" disables it (env OP_AGENT_HELPER_SOCKET / config helper_socket)")
	lhmURL := fs.String("lhm-url", "", "optional LibreHardwareMonitor /data.json URL for CPU/system power (env OP_AGENT_LHM_URL / config lhm_url)")
	certMode := fs.String("cert-mode", "", "certificate mode: off|files|proxy (proxy also runs the agent-side TLS proxy) (env OP_AGENT_CERT_MODE / config cert_mode)")
	certDir := fs.String("cert-dir", "", "directory certificate files are written into; required unless cert-mode=off (env OP_AGENT_CERT_DIR / config cert_dir)")
	certReloadCommand := fs.String("cert-reload-command", "", "local shell command run after a changed certificate is installed; never delivered by the gateway (env OP_AGENT_CERT_RELOAD_COMMAND / config cert_reload_command)")
	certPollIntervalStr := fs.String("cert-poll-interval", "", "certificate poll cadence, e.g. 15m; empty/0 = automatic by transport, floored at 1m (env OP_AGENT_CERT_POLL_INTERVAL / config cert_poll_interval)")
	caFile := fs.String("ca-file", "", "optional operator-managed CA bundle (env OP_AGENT_CA_FILE / config ca_file)")
	caCacheFile := fs.String("ca-cache-file", "", "optional agent-managed public CA cache (env OP_AGENT_CA_CACHE_FILE / config ca_cache_file)")
	caPEM := fs.String("ca-pem", "", "optional inline CA bootstrap PEM (env OP_AGENT_CA_PEM / config ca_pem)")
	transport := fs.String("transport", "", "telemetry transport: post|websocket (env OP_AGENT_TRANSPORT / config transport)")
	intervalStr := fs.String("interval", "", "collection interval, e.g. 1s (env OP_AGENT_INTERVAL / config interval)")
	systemReportIntervalStr := fs.String("system-report-interval", "", "hardware inventory re-send cadence, e.g. 30m (env OP_AGENT_SYSTEM_REPORT_INTERVAL / config system_report_interval)")
	tlsInsecure := fs.Bool("tls-insecure", false, "skip TLS certificate verification (env OP_AGENT_TLS_INSECURE / config tls_insecure)")
	// -v and --verbose are aliases for the same setting (detailed debug logging).
	vShort := fs.Bool("v", false, "verbose: emit detailed debug logs (env OP_AGENT_VERBOSE / config verbose)")
	vLong := fs.Bool("verbose", false, "alias for -v")
	configPath := fs.String("config", "", "path to a JSON config file (default: "+defaultConfigName+" next to the binary; env OP_AGENT_CONFIG)")
	runtimeSource := fs.String("runtime-source", "", "agent-managed model runtime spec source: gateway|file (env OP_AGENT_RUNTIME_SOURCE / config runtime_source)")
	runtimeConfigPath := fs.String("runtime-config", "", "path to a local runtime-config JSON file; required when runtime-source=file (env OP_AGENT_RUNTIME_CONFIG / config runtime_config)")
	runtimeCachePath := fs.String("runtime-cache", "", "path to the runtime process-state cache file (default: "+defaultRuntimeCacheName+" next to the binary; env OP_AGENT_RUNTIME_CACHE / config runtime_cache)")
	configFilesDir := fs.String("config-files-dir", "", "base directory the agent writes runtime-spec config files under (default: "+defaultConfigFilesDirName+" next to the binary; env OP_AGENT_CONFIG_FILES_DIR / config config_files_dir)")
	runtimeRouterBindHost := fs.String("runtime-router-bind", "", "bind host for the agent-managed model runtime's router port; empty = derive from the mesh identity, else all interfaces (env OP_AGENT_RUNTIME_ROUTER_BIND / config runtime_router_bind)")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	// Resolve the config file path: -config flag > OP_AGENT_CONFIG env >
	// server-agent.json next to the binary. A file that was explicitly requested
	// (flag/env) but cannot be read is an error; a missing default file is fine.
	path := *configPath
	explicit := path != ""
	if path == "" {
		path = strings.TrimSpace(getenv("OP_AGENT_CONFIG"))
		explicit = path != ""
	}
	if path == "" {
		path = defaultConfigPath()
	}
	file, fileKeys, err := readConfigFile(path, explicit)
	if err != nil {
		return Config{}, err
	}

	// resolveStr returns the flag value if the flag was set, else the env value
	// if non-empty, else the file value.
	resolveStr := func(flagName, flagVal, envKey, fileVal string) string {
		if set[flagName] {
			return flagVal
		}
		if v := strings.TrimSpace(getenv(envKey)); v != "" {
			return v
		}
		return fileVal
	}

	interval, err := resolveInterval(set["interval"], *intervalStr, getenv("OP_AGENT_INTERVAL"), file.Interval)
	if err != nil {
		return Config{}, err
	}
	systemReportInterval, err := resolveSystemReportInterval(set["system-report-interval"], *systemReportIntervalStr, getenv("OP_AGENT_SYSTEM_REPORT_INTERVAL"), file.SystemReportInterval)
	if err != nil {
		return Config{}, err
	}
	certPollInterval, err := resolveCertPollInterval(set["cert-poll-interval"], *certPollIntervalStr, getenv("OP_AGENT_CERT_POLL_INTERVAL"), file.CertPollInterval)
	if err != nil {
		return Config{}, err
	}

	installScriptTimeout, err := resolveInstallScriptTimeout(getenv("OP_AGENT_INSTALL_SCRIPT_TIMEOUT"), file.InstallScriptTimeout)
	if err != nil {
		return Config{}, err
	}

	helperSocketPath, helperSocketWarnings := resolveHelperSocket(strings.TrimSpace(resolveStr("helper-socket", *helperSocket, "OP_AGENT_HELPER_SOCKET", file.HelperSocket)))

	cfg := Config{
		GatewayURL:              strings.TrimSpace(resolveStr("gateway-url", *gatewayURL, "OP_AGENT_GATEWAY_URL", file.GatewayURL)),
		Token:                   resolveStr("token", *token, "OP_AGENT_TOKEN", file.Token),
		MetricsURL:              strings.TrimSpace(resolveStr("metrics-url", *metricsURL, "OP_AGENT_METRICS_URL", file.MetricsURL)),
		ModelStatusURL:          strings.TrimSpace(resolveStr("model-status-url", *modelStatusURL, "OP_AGENT_MODEL_STATUS_URL", file.ModelStatusURL)),
		ModelStatusFormat:       strings.TrimSpace(resolveStr("model-status-format", *modelStatusFormat, "OP_AGENT_MODEL_STATUS_FORMAT", file.ModelStatusFormat)),
		LHMURL:                  strings.TrimSpace(resolveStr("lhm-url", *lhmURL, "OP_AGENT_LHM_URL", file.LHMURL)),
		PowercapRoot:            strings.TrimSpace(resolveStr("powercap-root", *powercapRoot, "OP_AGENT_POWERCAP_ROOT", file.PowercapRoot)),
		HostpowerURL:            strings.TrimSpace(resolveStr("hostpower-url", *hostpowerURL, "OP_AGENT_HOSTPOWER_URL", file.HostpowerURL)),
		HostpowerToken:          strings.TrimSpace(resolveStr("hostpower-token", *hostpowerToken, "OP_AGENT_HOSTPOWER_TOKEN", file.HostpowerToken)),
		HostpowerTLSFingerprint: strings.TrimSpace(resolveStr("hostpower-tls-fingerprint", *hostpowerTLSFingerprint, "OP_AGENT_HOSTPOWER_TLS_FINGERPRINT", file.HostpowerTLSFingerprint)),
		HelperSocket:            helperSocketPath,
		CertMode:                strings.ToLower(strings.TrimSpace(resolveStr("cert-mode", *certMode, "OP_AGENT_CERT_MODE", file.CertMode))),
		CertDir:                 strings.TrimSpace(resolveStr("cert-dir", *certDir, "OP_AGENT_CERT_DIR", file.CertDir)),
		CertReloadCommand:       strings.TrimSpace(resolveStr("cert-reload-command", *certReloadCommand, "OP_AGENT_CERT_RELOAD_COMMAND", file.CertReloadCommand)),
		CertPollInterval:        certPollInterval,
		CAFile:                  resolveStr("ca-file", *caFile, "OP_AGENT_CA_FILE", file.CAFile),
		CACacheFile:             resolveStr("ca-cache-file", *caCacheFile, "OP_AGENT_CA_CACHE_FILE", file.CACacheFile),
		CAPEM:                   resolveStr("ca-pem", *caPEM, "OP_AGENT_CA_PEM", file.CAPEM),
		CertProxyRoutes:         file.CertProxyRoutes,
		CertProxyRoutesMode:     strings.ToLower(strings.TrimSpace(file.CertProxyRoutesMode)),
		Transport:               strings.ToLower(resolveStr("transport", *transport, "OP_AGENT_TRANSPORT", file.Transport)),
		Interval:                interval,
		SystemReportInterval:    systemReportInterval,
		TLSInsecure:             resolveBool(set["tls-insecure"], *tlsInsecure, getenv("OP_AGENT_TLS_INSECURE"), file.TLSInsecure),
		Verbose:                 resolveBool(set["v"] || set["verbose"], *vShort || *vLong, getenv("OP_AGENT_VERBOSE"), file.Verbose),

		RuntimeSource:                 strings.ToLower(strings.TrimSpace(resolveStr("runtime-source", *runtimeSource, "OP_AGENT_RUNTIME_SOURCE", file.RuntimeSource))),
		RuntimeConfigPath:             strings.TrimSpace(resolveStr("runtime-config", *runtimeConfigPath, "OP_AGENT_RUNTIME_CONFIG", file.RuntimeConfigPath)),
		RuntimeAllowedBinaries:        resolveStringList(getenv("OP_AGENT_RUNTIME_ALLOWED_BINARIES"), file.RuntimeAllowedBinaries),
		RuntimeAllowedDirs:            resolveStringList(getenv("OP_AGENT_RUNTIME_ALLOWED_DIRS"), file.RuntimeAllowedDirs),
		RuntimeAllowedLogDirs:         resolveStringList(getenv("OP_AGENT_RUNTIME_ALLOWED_LOG_DIRS"), file.RuntimeAllowedLogDirs),
		RuntimeAllowBinaryDirs:        resolveBool(false, false, getenv("OP_AGENT_RUNTIME_ALLOW_BINARY_DIRS"), file.RuntimeAllowBinaryDirs),
		RuntimeAllowInstalledBinaries: resolveBool(false, false, getenv("OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES"), file.RuntimeAllowInstalledBinaries),
		RuntimeWSLExe:                 resolveWSLExe(getenv("OP_AGENT_RUNTIME_WSL_EXE"), file.RuntimeWSLExe),
		AgentKey:                      resolveTrimmed(getenv("OP_AGENT_AGENT_KEY"), file.AgentKey),
		RuntimeWSLUser:                resolveTrimmed(getenv("OP_AGENT_RUNTIME_WSL_USER"), file.RuntimeWSLUser),
		StorageBinariesDir:            resolveTrimmed(getenv("OP_AGENT_STORAGE_BINARIES_DIR"), file.StorageBinariesDir),
		StorageModelsDir:              resolveTrimmed(getenv("OP_AGENT_STORAGE_MODELS_DIR"), file.StorageModelsDir),
		InstallBinariesDir:            resolveTrimmed(getenv("OP_AGENT_INSTALL_BINARIES_DIR"), file.InstallBinariesDir),
		InstallModelsDir:              resolveTrimmed(getenv("OP_AGENT_INSTALL_MODELS_DIR"), file.InstallModelsDir),
		InstallAllowScripts:           resolveBool(false, false, getenv("OP_AGENT_INSTALL_ALLOW_SCRIPTS"), file.InstallAllowScripts),
		InstallScriptTimeout:          installScriptTimeout,
		InstallWSLRoots:               resolveStringList(getenv("OP_AGENT_INSTALL_WSL_ROOTS"), file.InstallWSLRoots),
		InstallWSLHelpers:             resolveStringList(getenv("OP_AGENT_INSTALL_WSL_HELPERS"), file.InstallWSLHelpers),
		StorageListen:                 resolveTrimmed(getenv("OP_AGENT_STORAGE_LISTEN"), file.StorageListen),
		StorageListenPort:             resolveOptInt(getenv("OP_AGENT_STORAGE_LISTEN_PORT"), file.StorageListenPort, DefaultStorageListenPort),
		StorageHFTokenEnv:             resolveTrimmed(getenv("OP_AGENT_STORAGE_HF_TOKEN_ENV"), file.StorageHFTokenEnv),
		StorageHFEndpoint:             resolveTrimmed(getenv("OP_AGENT_STORAGE_HF_ENDPOINT"), file.StorageHFEndpoint),
		StorageMaxConcurrentTransfers: resolveOptInt(getenv("OP_AGENT_STORAGE_MAX_CONCURRENT_TRANSFERS"), file.StorageMaxConcurrentTransfers, DefaultStorageMaxConcurrentTransfers),
		StorageMaxTransferMbps:        resolveInt(getenv("OP_AGENT_STORAGE_MAX_TRANSFER_MBPS"), file.StorageMaxTransferMbps),
		MirrorDir:                     resolveTrimmed(getenv("OP_AGENT_MIRROR_DIR"), file.MirrorDir),
		MirrorAllowInternet:           resolveBool(false, false, getenv("OP_AGENT_MIRROR_ALLOW_INTERNET"), file.MirrorAllowInternet),
		MirrorMaxBytes:                resolveOptInt64(getenv("OP_AGENT_MIRROR_MAX_BYTES"), file.MirrorMaxBytes, 0),
		MirrorToolUV:                  resolveTrimmed(getenv("OP_AGENT_MIRROR_TOOL_UV"), file.MirrorToolUV),
		MirrorToolAptGet:              resolveTrimmed(getenv("OP_AGENT_MIRROR_TOOL_APT_GET"), file.MirrorToolAptGet),
		MirrorClient:                  resolveBool(false, false, getenv("OP_AGENT_MIRROR_CLIENT"), file.MirrorClient),
		MirrorClientPort:              resolveOptInt(getenv("OP_AGENT_MIRROR_CLIENT_PORT"), file.MirrorClientPort, DefaultMirrorClientPort),
		MirrorClientOCIBasePort:       resolveOptInt(getenv("OP_AGENT_MIRROR_CLIENT_OCI_BASE_PORT"), file.MirrorClientOCIBasePort, DefaultMirrorClientOCIBasePort),
		RuntimeCachePath:              strings.TrimSpace(resolveStr("runtime-cache", *runtimeCachePath, "OP_AGENT_RUNTIME_CACHE", file.RuntimeCachePath)),
		ConfigFilesDir:                strings.TrimSpace(resolveStr("config-files-dir", *configFilesDir, "OP_AGENT_CONFIG_FILES_DIR", file.ConfigFilesDir)),
		RuntimeRouterBindHost:         strings.TrimSpace(resolveStr("runtime-router-bind", *runtimeRouterBindHost, "OP_AGENT_RUNTIME_ROUTER_BIND", file.RuntimeRouterBindHost)),

		RuntimeLogBufferBytes:      resolveInt(getenv("OP_AGENT_RUNTIME_LOG_BUFFER_BYTES"), file.RuntimeLogBufferBytes),
		RuntimeLogBufferTotalBytes: resolveInt(getenv("OP_AGENT_RUNTIME_LOG_BUFFER_TOTAL_BYTES"), file.RuntimeLogBufferTotalBytes),

		VRAMHeadroomMB:      resolveVRAMHeadroomMB(getenv("OP_AGENT_VRAM_HEADROOM_MB")),
		HostRAMReserveMB:    resolveHostRAMReserveMB(getenv("OP_AGENT_HOST_RAM_RESERVE_MB")),
		WSLRAMReserveMB:     resolveWSLRAMReserveMB(getenv("OP_AGENT_WSL_RAM_RESERVE_MB")),
		RAMBootstrapGuessMB: resolveRAMBootstrapGuessMB(getenv("OP_AGENT_RAM_BOOTSTRAP_GUESS_MB")),

		EvictionGraceSeconds: resolveEvictionGraceSeconds(getenv("OP_AGENT_EVICTION_GRACE_SECONDS")),
	}
	if cfg.Transport == "" {
		cfg.Transport = TransportWebSocket
	}
	if cfg.CertMode == "" {
		cfg.CertMode = CertModeOff
	}
	if cfg.CertProxyRoutesMode == "" {
		cfg.CertProxyRoutesMode = CertProxyRoutesModeFallback
	}
	if cfg.RuntimeSource == "" {
		cfg.RuntimeSource = RuntimeSourceGateway
	}
	if cfg.StorageHFEndpoint == "" {
		cfg.StorageHFEndpoint = DefaultStorageHFEndpoint
	}
	if cfg.RuntimeCachePath == "" {
		cfg.RuntimeCachePath = defaultRuntimeCachePath()
	}
	if cfg.ConfigFilesDir == "" {
		cfg.ConfigFilesDir = defaultConfigFilesDir()
	}
	cfg.CAFile = resolvePathAgainstConfig(cfg.CAFile, path)
	cfg.CACacheFile = resolvePathAgainstConfig(cfg.CACacheFile, path)
	cfg.RuntimeConfigPath = resolvePathAgainstConfig(cfg.RuntimeConfigPath, path)
	cfg.RuntimeCachePath = resolvePathAgainstConfig(cfg.RuntimeCachePath, path)
	cfg.ConfigFilesDir = resolvePathAgainstConfig(cfg.ConfigFilesDir, path)
	// Absent values were defaulted above, so a zero here was set explicitly
	// (file or env) and is refused whatever the role state.
	if cfg.StorageListenPort == 0 {
		return Config{}, fmt.Errorf("storage_listen_port must be 1..65535, got 0")
	}
	if cfg.StorageMaxConcurrentTransfers == 0 {
		return Config{}, fmt.Errorf("storage_max_concurrent_transfers must be 1..16, got 0")
	}
	if cfg.MirrorClientPort == 0 {
		return Config{}, fmt.Errorf("mirror_client_port must be 1024..65535, got 0")
	}
	if cfg.MirrorClientOCIBasePort == 0 {
		return Config{}, fmt.Errorf("mirror_client_oci_base_port must be 1024..65535, got 0")
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	if n, ok := normalizeHostpowerFingerprint(cfg.HostpowerTLSFingerprint); ok {
		cfg.HostpowerTLSFingerprint = n
	}
	cfg.Warnings = append(runtimeAllowlistWarnings(cfg, fileKeys, getenv), hostpowerWarnings(cfg)...)
	cfg.Warnings = append(cfg.Warnings, helperSocketWarnings...)
	return cfg, nil
}

// configGOOS is the OS resolveHelperSocket decides for; a variable so tests
// can exercise the Linux and non-Linux branches on any host.
var configGOOS = runtime.GOOS

// defaultHelperSocket is the Linux default for helper_socket. It equals
// collector.HelperDefaultSocket (pinned by TestHelperSocketDefaultLinux); a
// copy, so config stays free of the collector and its dependencies.
const defaultHelperSocket = "/run/op-agent-helper/agent.sock"

// helperSocketOff is the helper_socket value that disables the helper. An
// empty value cannot: resolveStr treats an empty env var as unset.
const helperSocketOff = "off"

// resolveHelperSocket turns the trimmed helper_socket value into the socket
// the agent uses ("" = helper off) plus any startup warnings. "off" disables
// it everywhere; on Linux an unset value means defaultHelperSocket and a
// relative path is refused; on any other OS a set path is ignored.
func resolveHelperSocket(raw string) (string, []string) {
	switch {
	case strings.EqualFold(raw, helperSocketOff):
		return "", nil
	case configGOOS != "linux":
		if raw != "" {
			return "", []string{"helper_socket is set but the helper is only used on Linux; ignored"}
		}
		return "", nil
	case raw == "":
		return defaultHelperSocket, nil
	case !strings.HasPrefix(raw, "/"):
		return "", []string{"helper_socket must be an absolute path; the helper source stays off"}
	}
	return raw, nil
}

// hostpowerWarnings returns the startup warnings for the hostpower HTTP
// options: a token without a URL (the token is unused) and a URL the guest
// collector cannot use (no http:// or https:// scheme, or no host). The agent
// starts regardless; a warning never contains the token or the URL itself
// (a URL may carry a password in its userinfo).
func hostpowerWarnings(cfg Config) []string {
	var w []string
	_, fpOK := normalizeHostpowerFingerprint(cfg.HostpowerTLSFingerprint)
	if cfg.HostpowerTLSFingerprint != "" && !fpOK {
		w = append(w, "hostpower_tls_fingerprint is not a SHA-256 fingerprint (64 hex digits, ':' separators allowed); every hostpower request will fail")
	}
	if cfg.HostpowerTLSFingerprint != "" && cfg.HostpowerURL == "" {
		w = append(w, "hostpower_tls_fingerprint is set but hostpower_url is empty: the fingerprint is unused and the hostpower HTTP source stays off")
	}
	if cfg.HostpowerToken != "" && cfg.HostpowerURL == "" {
		w = append(w, "hostpower_token is set but hostpower_url is empty: the token is unused and the hostpower HTTP source stays off")
	}
	if cfg.HostpowerURL != "" {
		u, err := url.Parse(cfg.HostpowerURL)
		switch {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
			w = append(w, "hostpower_url must be an http:// or https:// URL with a host (for example http://<host>:9873); every hostpower request will fail")
		case u.Scheme == "http" && cfg.HostpowerTLSFingerprint != "":
			w = append(w, "hostpower_tls_fingerprint requires an https:// hostpower_url; every hostpower request will fail")
		case u.Scheme == "https" && cfg.HostpowerTLSFingerprint == "":
			w = append(w, "hostpower_url is https:// without hostpower_tls_fingerprint: the certificate must chain to a system CA and match the host name; a self-signed hostpower certificate fails every request")
		}
	}
	return w
}

// ValidHostpowerFingerprint reports whether s is a SHA-256 certificate
// fingerprint as hostpower_tls_fingerprint accepts it (64 hex digits, ':'
// separators allowed, any case, surrounding whitespace ignored).
func ValidHostpowerFingerprint(s string) bool {
	_, ok := normalizeHostpowerFingerprint(s)
	return ok
}

// normalizeHostpowerFingerprint trims s, drops ':' separators and lowercases
// it; ok is true only for exactly 64 hex digits. It mirrors
// collector.ParseHostpowerFingerprint (config may not import collector).
func normalizeHostpowerFingerprint(s string) (string, bool) {
	n := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), ":", ""))
	if len(n) != 64 {
		return "", false
	}
	for _, c := range n {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return n, true
}

// removedWSLSettings maps each removed WSL allowlist setting (config key and
// env var) to the list its wsl:// entries now belong in.
var removedWSLSettings = []struct{ key, env string }{
	{"runtime_wsl_allowed_distros", "OP_AGENT_RUNTIME_WSL_ALLOWED_DISTROS"},
	{"runtime_wsl_allowed_binaries", "OP_AGENT_RUNTIME_WSL_ALLOWED_BINARIES"},
	{"runtime_wsl_allowed_dirs", "OP_AGENT_RUNTIME_WSL_ALLOWED_DIRS"},
}

// runtimeAllowlistWarnings builds Config.Warnings: one per removed WSL setting
// still present (file key or non-empty env var), and one per malformed wsl://
// or look-alike entry in the two allowlists. The agent starts regardless. A
// removed setting is ignored. A malformed wsl:// entry permits nothing; in
// runtime_allowed_dirs it is also ignored but keeps WSL work_dir containment
// on. A look-alike (a wsl: entry whose scheme is not exactly lowercase wsl://)
// is not a WSL entry and is treated as a native path.
func runtimeAllowlistWarnings(cfg Config, fileKeys map[string]bool, getenv func(string) string) []string {
	w := removedWSLSettingWarnings(fileKeys, getenv)
	for _, list := range []struct {
		name    string
		entries []string
	}{{"runtime_allowed_binaries", cfg.RuntimeAllowedBinaries}, {"runtime_allowed_dirs", cfg.RuntimeAllowedDirs}, {"runtime_allowed_log_dirs", cfg.RuntimeAllowedLogDirs}} {
		for i, e := range list.entries {
			if msg := allowlistEntryWarning(list.name, i, e); msg != "" {
				w = append(w, msg)
			}
		}
	}
	return w
}

// removedWSLSettingWarnings returns one warning per removed WSL setting that is
// still present (file key or non-empty env var).
func removedWSLSettingWarnings(fileKeys map[string]bool, getenv func(string) string) []string {
	var w []string
	for _, r := range removedWSLSettings {
		if fileKeys[r.key] || strings.TrimSpace(getenv(r.env)) != "" {
			w = append(w, fmt.Sprintf("%s (env %s) is no longer supported and is ignored: allowlist a WSL binary as a wsl://<distro>/<absolute Linux path> entry in runtime_allowed_binaries and a WSL work_dir prefix in runtime_allowed_dirs", r.key, r.env))
		}
	}
	return w
}

// allowlistEntryWarning returns the warning for entry e at index i of the named
// allowlist, or "" when the entry is fine.
func allowlistEntryWarning(listName string, i int, e string) string {
	isDirs := listName == "runtime_allowed_dirs"
	isLogDirs := listName == "runtime_allowed_log_dirs"
	if wslentry.Is(e) {
		if _, _, ok := wslentry.Parse(e); ok {
			return ""
		}
		msg := "%s[%d] is a malformed wsl:// entry and permits nothing (expected wsl://<distro>/<absolute Linux path>, lowercase scheme, forward slashes)"
		if isDirs {
			msg = "%s[%d] is a malformed wsl:// entry and is ignored, but WSL work_dir containment stays on: only well-formed wsl:// dir entries (and binary dirs with runtime_allow_binary_dirs) permit a WSL work_dir (expected wsl://<distro>/<absolute Linux path>, lowercase scheme, forward slashes)"
		}
		if isLogDirs {
			msg = "%s[%d] is a malformed wsl:// entry and is ignored: only well-formed wsl://<distro>/<absolute Linux path> entries permit log files of WSL specs (lowercase scheme, forward slashes)"
		}
		return fmt.Sprintf(msg, listName, i)
	}
	if !wslentry.LooksLike(e) {
		if isLogDirs && !isAbsoluteLogDirEntry(e) {
			return fmt.Sprintf("%s[%d] is not an absolute path and can never match a resolved log file path: it is ignored (use an absolute path such as /var/log/models or C:\\logs)", listName, i)
		}
		return ""
	}
	msg := "%s[%d] looks like a WSL entry but is not wsl:// (the scheme must be exactly lowercase wsl://); it is not a WSL entry and is treated as a native path"
	if isDirs {
		msg += ", and WSL work_dir containment stays on"
	}
	return fmt.Sprintf(msg, listName, i)
}

// isAbsoluteLogDirEntry reports whether a native runtime_allowed_log_dirs
// entry is absolute on either platform's syntax: a leading slash or
// backslash (UNC included), or a drive letter followed by a separator. The
// check is lexical and OS-independent on purpose, so a config written for
// Windows is judged the same when validated elsewhere.
func isAbsoluteLogDirEntry(e string) bool {
	if e == "" {
		return false
	}
	if e[0] == '/' || e[0] == '\\' {
		return true
	}
	return len(e) >= 3 && e[1] == ':' && (e[2] == '/' || e[2] == '\\') &&
		(e[0] >= 'A' && e[0] <= 'Z' || e[0] >= 'a' && e[0] <= 'z')
}

// resolveInt applies env > file for a plain integer setting that (per the
// RuntimeAllowedBinaries/CertProxyRoutes precedent this family follows) has
// no flag layer. An env value that is absent, blank, or not a base-10 integer
// falls through to the file value rather than failing the whole load: these
// are byte-size tuning knobs, and refusing to start an agent -- taking every
// model on the host down with it -- over a fat-fingered buffer size would be
// wildly out of proportion to the mistake. The consumer clamps whatever
// arrives (runtime.NewLogStore), so an absurd value is bounded, not obeyed.
func resolveInt(envVal string, fileVal int) int {
	if v := strings.TrimSpace(envVal); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fileVal
}

// resolveOptInt is resolveInt with a default for an ABSENT value: env (when a
// base-10 integer; a blank or malformed env value falls through, exactly like
// resolveInt) > file (a pointer, so an explicit 0 is kept) > def.
func resolveOptInt(envVal string, fileVal *int, def int) int {
	if v := strings.TrimSpace(envVal); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	if fileVal != nil {
		return *fileVal
	}
	return def
}

// resolveOptInt64 is resolveOptInt for an int64 setting: env (when a base-10
// integer; a blank or malformed env value falls through) > file (a pointer,
// so an explicit 0 is kept) > def.
func resolveOptInt64(envVal string, fileVal *int64, def int64) int64 {
	if v := strings.TrimSpace(envVal); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	if fileVal != nil {
		return *fileVal
	}
	return def
}

// resolveVRAMHeadroomMB parses the env-only OP_AGENT_VRAM_HEADROOM_MB: a
// non-negative base-10 integer number of MB, default 0. 0 is a real value (hold
// nothing back), so it is accepted as itself rather than treated as "unset". An
// absent, blank, malformed, fractional or negative value yields the default 0
// instead of failing the whole load, for the same reason resolveInt falls
// through: refusing to start an agent -- taking every model on the host down
// with it -- over a mistyped tuning knob would be out of proportion. A negative
// headroom is specifically not honoured because it would raise the derived VRAM
// budget above the device's own memory.
func resolveVRAMHeadroomMB(envVal string) int {
	if v := strings.TrimSpace(envVal); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return 0
}

// resolveHostRAMReserveMB parses the env-only OP_AGENT_HOST_RAM_RESERVE_MB: a
// non-negative base-10 integer number of MB, default DefaultHostRAMReserveMB.
// 0 is a real value (reserve nothing), so it is accepted as itself rather than
// treated as "unset". An absent, blank, malformed, fractional or negative value
// yields the default instead of failing the whole load, for the same reason
// resolveVRAMHeadroomMB does: refusing to start an agent -- taking every model
// on the host down with it -- over a mistyped tuning knob would be out of
// proportion. A negative reserve is specifically not honoured because it would
// raise the host-RAM pool above the memory the host has available.
func resolveHostRAMReserveMB(envVal string) int {
	if v := strings.TrimSpace(envVal); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return DefaultHostRAMReserveMB
}

// resolveTrimmed applies env (if non-blank) > file for a plain string setting,
// trimming whitespace so a stray space in a service definition cannot turn a
// valid value into an unmatchable one.
func resolveTrimmed(envVal, fileVal string) string {
	if v := strings.TrimSpace(envVal); v != "" {
		return v
	}
	return strings.TrimSpace(fileVal)
}

// resolveWSLExe is resolveTrimmed with the platform default as the last resort:
// an operator who set nothing gets the standard wsl.exe on Windows and "" (WSL
// not configured) elsewhere.
func resolveWSLExe(envVal, fileVal string) string {
	if v := resolveTrimmed(envVal, fileVal); v != "" {
		return v
	}
	return defaultWSLExe()
}

// resolveWSLRAMReserveMB parses the env-only OP_AGENT_WSL_RAM_RESERVE_MB with
// exactly resolveHostRAMReserveMB's rules (non-negative base-10 integer, 0 is a
// real value, anything unusable yields the default rather than failing the
// load) and the default DefaultWSLRAMReserveMB.
func resolveWSLRAMReserveMB(envVal string) int {
	if v := strings.TrimSpace(envVal); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return DefaultWSLRAMReserveMB
}

// resolveRAMBootstrapGuessMB parses the env-only OP_AGENT_RAM_BOOTSTRAP_GUESS_MB:
// a non-negative base-10 integer number of MB, default DefaultRAMBootstrapGuessMB.
// 0 is a real value (turn the cold-start guess off, so an unknown-RAM spec starts
// unconstrained), so it is accepted as itself rather than treated as "unset". An
// absent, blank, malformed, fractional or negative value yields the default
// instead of failing the whole load, for the same reason resolveHostRAMReserveMB
// does: a mistyped tuning knob must not take the agent, and every model on the
// host, down with it. A negative guess is not honoured -- a negative charge would
// read as "needs less than nothing" and defeat the whole point of a conservative
// floor.
func resolveRAMBootstrapGuessMB(envVal string) int {
	if v := strings.TrimSpace(envVal); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return DefaultRAMBootstrapGuessMB
}

// resolveEvictionGraceSeconds parses the env-only OP_AGENT_EVICTION_GRACE_SECONDS:
// a base-10 integer number of seconds from 0 to MaxEvictionGraceSeconds, default
// DefaultEvictionGraceSeconds. 0 is a real value (the grace window off, so an idle
// model is evictable at once), so it is accepted as itself rather than treated as
// "unset". An absent, blank, malformed, fractional, negative or too-large value
// yields the default instead of failing the whole load, for the same reason
// resolveRAMBootstrapGuessMB does: a mistyped tuning knob must not take the agent,
// and every model on the host, down with it. A negative grace is not honoured --
// it would read as "off" while looking like a setting -- and neither is one past
// MaxEvictionGraceSeconds, which would overflow the duration it becomes.
func resolveEvictionGraceSeconds(envVal string) int {
	if v := strings.TrimSpace(envVal); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= MaxEvictionGraceSeconds {
			return n
		}
	}
	return DefaultEvictionGraceSeconds
}

// resolveStringList applies env(if non-empty, comma-separated) > file for a
// structured slice field that (per the CertProxyRoutes precedent) has no
// flag layer. Each comma-separated env entry is trimmed of surrounding
// whitespace; empty entries (e.g. a trailing comma) are dropped. A file
// value is returned exactly as decoded (nil when the key is absent), so
// "never configured" stays distinguishable from "configured empty" the same
// way CertProxyRoutes does.
func resolveStringList(envVal string, fileVal []string) []string {
	if v := strings.TrimSpace(envVal); v != "" {
		parts := strings.Split(v, ",")
		result := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				result = append(result, p)
			}
		}
		return result
	}
	return fileVal
}

// defaultRuntimeCachePath is server-agent-runtime.cache.json in the binary's
// own directory (the defaultConfigPath precedent).
func defaultRuntimeCachePath() string {
	exe, err := executable()
	if err != nil {
		return defaultRuntimeCacheName
	}
	return filepath.Join(filepath.Dir(exe), defaultRuntimeCacheName)
}

// defaultConfigFilesDir is server-agent-config-files in the binary's own
// directory (the defaultRuntimeCachePath precedent).
func defaultConfigFilesDir() string {
	exe, err := executable()
	if err != nil {
		return defaultConfigFilesDirName
	}
	return filepath.Join(filepath.Dir(exe), defaultConfigFilesDirName)
}

// resolvePathAgainstConfig makes a relative path independent of the process
// working directory by anchoring it beside the selected config file. It runs
// only after flag > env > file precedence has selected the final value.
func resolvePathAgainstConfig(value, configPath string) string {
	value = strings.TrimSpace(value)
	if value == "" || filepath.IsAbs(value) {
		return value
	}
	base := configPath
	if abs, err := filepath.Abs(configPath); err == nil {
		base = abs
	}
	return filepath.Clean(filepath.Join(filepath.Dir(base), value))
}

// resolveInterval applies flag > env > file > default for the duration, then enforces
// the agentMinInterval floor. A non-positive value falls back to the default; a
// positive value below the floor is clamped up with a warning.
func resolveInterval(flagSet bool, flagVal, envVal, fileVal string) (time.Duration, error) {
	raw := ""
	switch {
	case flagSet:
		raw = strings.TrimSpace(flagVal)
	case strings.TrimSpace(envVal) != "":
		raw = strings.TrimSpace(envVal)
	case strings.TrimSpace(fileVal) != "":
		raw = strings.TrimSpace(fileVal)
	default:
		return defaultInterval, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid interval %q: %w", raw, err)
	}
	if d <= 0 {
		slog.Warn("interval must be positive; using default", "value", raw, "default", defaultInterval.String())
		return defaultInterval, nil
	}
	if d < agentMinInterval {
		slog.Warn("interval below floor; clamping up", "value", raw, "floor", agentMinInterval.String())
		return agentMinInterval, nil
	}
	return d, nil
}

// resolveSystemReportInterval applies flag > env > file > default (30m) and floors
// at minSystemReportInterval (1m). A non-positive value falls back to the default.
func resolveSystemReportInterval(flagSet bool, flagVal, envVal, fileVal string) (time.Duration, error) {
	raw := ""
	switch {
	case flagSet:
		raw = strings.TrimSpace(flagVal)
	case strings.TrimSpace(envVal) != "":
		raw = strings.TrimSpace(envVal)
	case strings.TrimSpace(fileVal) != "":
		raw = strings.TrimSpace(fileVal)
	default:
		return defaultSystemReportInterval, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid system-report-interval %q: %w", raw, err)
	}
	if d <= 0 {
		return defaultSystemReportInterval, nil
	}
	if d < minSystemReportInterval {
		return minSystemReportInterval, nil
	}
	return d, nil
}

// resolveCertPollInterval applies flag > env > file for the certificate-poll
// cadence. There is deliberately NO built-in default DURATION: an empty value
// (unset, or explicitly "0"/"0s") means AUTOMATIC and MUST resolve to a plain
// 0 — Task 5b picks the concrete cadence from the transport (websocket -> 6h,
// post -> 15m), and it can only tell "never configured" from "configured to
// the floor" if 0 stays exactly 0 here (never floored, never defaulted to
// something else). A negative value is rejected outright; a positive value
// under certPollFloor is clamped UP (never silently accepted as-is and never
// treated as automatic) — polling a certificate/key-serving endpoint every few
// seconds is a self-inflicted denial of service.
func resolveCertPollInterval(flagSet bool, flagVal, envVal, fileVal string) (time.Duration, error) {
	raw := ""
	switch {
	case flagSet:
		raw = strings.TrimSpace(flagVal)
	case strings.TrimSpace(envVal) != "":
		raw = strings.TrimSpace(envVal)
	default:
		raw = strings.TrimSpace(fileVal)
	}
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid cert-poll-interval %q: %w", raw, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("cert-poll-interval must not be negative: %q", raw)
	}
	if d == 0 {
		return 0, nil
	}
	if d < certPollFloor {
		slog.Warn("cert-poll-interval below floor; clamping up", "value", raw, "floor", certPollFloor.String())
		return certPollFloor, nil
	}
	return d, nil
}

// resolveBool applies flag(if set) > env(if set) > file > default(false).
func resolveBool(flagSet, flagVal bool, envVal string, fileVal *bool) bool {
	if flagSet {
		return flagVal
	}
	if v := strings.TrimSpace(envVal); v != "" {
		return envBool(v)
	}
	if fileVal != nil {
		return *fileVal
	}
	return false
}

// defaultConfigPath is server-agent.json in the binary's own directory.
func defaultConfigPath() string {
	exe, err := executable()
	if err != nil {
		return defaultConfigName
	}
	return filepath.Join(filepath.Dir(exe), defaultConfigName)
}

// readConfigFile reads and parses the JSON config. A missing file returns a zero
// fileConfig with no error UNLESS it was explicitly requested (flag/env). Bad
// JSON is always an error. The second result is the set of top-level keys the
// file carries WITH a value (not null, not []), which Load uses to spot a
// removed setting (fileConfig has no field for those, and unknown keys are
// otherwise ignored).
func readConfigFile(path string, explicit bool) (fileConfig, map[string]bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !explicit {
			return fileConfig{}, nil, nil
		}
		return fileConfig{}, nil, fmt.Errorf("read config %s: %w", path, err)
	}
	data = stripJSONLineComments(data)
	var fc fileConfig
	if err := json.Unmarshal(data, &fc); err != nil {
		return fileConfig{}, nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(data, &raw) // the document parsed above, so this cannot fail on syntax
	keys := make(map[string]bool, len(raw))
	for k, v := range raw {
		// Only a key that carries a value counts: null and [] configure nothing
		// (every config generated since #390 holds the removed keys as []).
		var compact bytes.Buffer
		if json.Compact(&compact, v) != nil {
			continue
		}
		switch compact.String() {
		case "null", "[]":
		default:
			keys[k] = true
		}
	}
	return fc, keys, nil
}

// stripJSONLineComments removes whole-line `//` comments so the config file can carry
// human-readable annotations (the portal-generated server-agent.json is commented).
// Only lines whose first non-whitespace characters are `//` are dropped; a `//` inside
// a value (e.g. an `https://` URL) sits on a data line and is preserved. Block comments
// and trailing (end-of-line) comments are NOT supported. A comment-free file is
// unchanged, so this is backward compatible.
func stripJSONLineComments(data []byte) []byte {
	lines := bytes.Split(data, []byte("\n"))
	kept := lines[:0]
	for _, ln := range lines {
		if bytes.HasPrefix(bytes.TrimSpace(ln), []byte("//")) {
			continue
		}
		kept = append(kept, ln)
	}
	return bytes.Join(kept, []byte("\n"))
}

// Defaults of the storage-server settings.
const (
	DefaultStorageListenPort             = 8700
	DefaultStorageHFEndpoint             = "https://huggingface.co"
	DefaultStorageMaxConcurrentTransfers = 2
)

// DefaultMirrorClientPort is the default port of the mirror client's
// forwarder, which listens on loopback and, with container access, also on
// the docker0 bridge.
const DefaultMirrorClientPort = 7480

// DefaultMirrorClientOCIBasePort is the default first port of the mirror
// client's per-source OCI listeners.
const DefaultMirrorClientOCIBasePort = 7481

// The install_script_timeout default and range.
const (
	DefaultInstallScriptTimeout = 2 * time.Hour
	minInstallScriptTimeout     = time.Minute
	maxInstallScriptTimeout     = 24 * time.Hour
)

// resolveInstallScriptTimeout applies env > file > DefaultInstallScriptTimeout
// to install_script_timeout. A value that does not parse as a Go duration, or
// lies outside 1m..24h, is a startup error.
func resolveInstallScriptTimeout(envVal, fileVal string) (time.Duration, error) {
	raw := strings.TrimSpace(envVal)
	if raw == "" {
		raw = strings.TrimSpace(fileVal)
	}
	if raw == "" {
		return DefaultInstallScriptTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid install_script_timeout %q: %w", raw, err)
	}
	if d < minInstallScriptTimeout || d > maxInstallScriptTimeout {
		return 0, fmt.Errorf("install_script_timeout must be 1m..24h, got %q", raw)
	}
	return d, nil
}

var storageHFTokenEnvRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// StorageConfigured reports whether either storage directory is set.
func (c Config) StorageConfigured() bool {
	return c.StorageBinariesDir != "" || c.StorageModelsDir != ""
}

// MirrorConfigured reports whether mirror_dir is set: the storage server then
// serves the mirror (Validate requires a storage directory with it).
func (c Config) MirrorConfigured() bool {
	return c.MirrorDir != ""
}

// MirrorClientEnabled reports whether the operator opted into the mirror
// client (mirror_client): the agent then runs the forwarder.
func (c Config) MirrorClientEnabled() bool {
	return c.MirrorClient
}

// InstallConfigured reports whether either install directory is set: the agent
// can then act as a copy target.
func (c Config) InstallConfigured() bool {
	return c.InstallBinariesDir != "" || c.InstallModelsDir != ""
}

// WSLInstallTarget is one configured WSL install root with its distro's
// helper (InstallWSLTargets).
type WSLInstallTarget struct {
	// Distro is the distro name as the root entry spells it; Root and
	// Helper are Linux absolute paths inside it.
	Distro, Root, Helper string
}

// InstallWSLTargets pairs every install_wsl_roots entry with its distro's
// install_wsl_helpers entry, in the order of the roots. It reads a validated
// Config (Validate): entries that do not parse are skipped.
func (c Config) InstallWSLTargets() []WSLInstallTarget {
	helpers := map[string]string{}
	for _, e := range c.InstallWSLHelpers {
		if d, p, ok := wslentry.Parse(e); ok {
			helpers[strings.ToLower(d)] = p
		}
	}
	out := make([]WSLInstallTarget, 0, len(c.InstallWSLRoots))
	for _, e := range c.InstallWSLRoots {
		if d, p, ok := wslentry.Parse(e); ok {
			out = append(out, WSLInstallTarget{Distro: d, Root: p, Helper: helpers[strings.ToLower(d)]})
		}
	}
	return out
}

// MaxWSLInstallRoots bounds install_wsl_roots: the agent reports native plus
// one copy target per root, and the gateway refuses a targets list of more
// than nine rows as a whole (gateway maxInstallTargets), which would hide
// every WSL target.
const MaxWSLInstallRoots = 8

// validateWSLInstall checks install_wsl_roots and install_wsl_helpers. Each
// entry is wsl://<distro>/<path> (wslentry.Parse) with a clean absolute Linux
// path other than "/"; each list names a distro at most once (WSL names are
// case-insensitive) and the roots at most MaxWSLInstallRoots distros; every
// root's distro has a helper and every helper's distro a root. Roots need runtime_wsl_exe, a runtime_wsl_user that is not
// refused (wslentry.UserRefused: the helper never runs as root) and a native
// install dir: a WSL copy is pulled and staged natively before it is
// streamed into the distro. The non-Windows precedent of the WSL execution
// mode holds here too: nothing refuses the settings off Windows, but
// runtime_wsl_exe has no default there, so an operator must name one.
func (c Config) validateWSLInstall() error {
	roots, err := parseWSLInstallList("install_wsl_roots", c.InstallWSLRoots)
	if err != nil {
		return err
	}
	if len(roots) > MaxWSLInstallRoots {
		return fmt.Errorf("install_wsl_roots has %d entries, at most %d are allowed: the gateway accepts at most %d copy targets per agent (native plus the WSL roots)", len(roots), MaxWSLInstallRoots, MaxWSLInstallRoots+1)
	}
	helpers, err := parseWSLInstallList("install_wsl_helpers", c.InstallWSLHelpers)
	if err != nil {
		return err
	}
	for i, d := range roots {
		if !slices.Contains(helpers, d) {
			return fmt.Errorf("install_wsl_roots[%d] names a distro that has no install_wsl_helpers entry: every WSL install root needs its distro's install helper", i)
		}
	}
	for i, d := range helpers {
		if !slices.Contains(roots, d) {
			return fmt.Errorf("install_wsl_helpers[%d] names a distro that has no install_wsl_roots entry", i)
		}
	}
	if len(roots) == 0 {
		return nil
	}
	switch {
	case c.RuntimeWSLExe == "":
		return fmt.Errorf("install_wsl_roots needs runtime_wsl_exe: the agent reaches the distro through wsl.exe")
	case wslentry.UserRefused(c.RuntimeWSLUser):
		return fmt.Errorf("install_wsl_roots needs a runtime_wsl_user other than root: the install helper never runs as root")
	case !c.InstallConfigured():
		return fmt.Errorf("install_wsl_roots needs install_binaries_dir or install_models_dir: WSL copies are pulled and staged in the native install directory of their kind")
	}
	return nil
}

// parseWSLInstallList checks one of the two WSL install lists and returns
// its lowercased distros in entry order (index i is entry i), so every error
// names the first offending entry.
func parseWSLInstallList(key string, entries []string) ([]string, error) {
	distros := make([]string, 0, len(entries))
	for i, e := range entries {
		d, p, ok := wslentry.Parse(e)
		if !ok || p == "/" || path.Clean(p) != p {
			return nil, fmt.Errorf("%s[%d] must be wsl://<distro>/<absolute Linux path> with a clean path other than / (lowercase scheme, forward slashes), got %q", key, i, e)
		}
		ld := strings.ToLower(d)
		if j := slices.Index(distros, ld); j >= 0 {
			return nil, fmt.Errorf("%s[%d] names the same distro as %s[%d]: at most one entry per distro", key, i, key, j)
		}
		distros = append(distros, ld)
	}
	return distros, nil
}

// TransferCachePath is where the last known-good transfer document is cached,
// beside the runtime cache.
func (c Config) TransferCachePath() string {
	return filepath.Join(filepath.Dir(c.RuntimeCachePath), "server-agent-transfers.cache.json")
}

// InstallLedgerPath is where the install ledger (every package installed
// through a verified copy job) lives, beside the runtime cache in the agent's
// own state directory. Validate refuses a layout that puts it inside an
// install or storage directory.
func (c Config) InstallLedgerPath() string {
	return filepath.Join(filepath.Dir(c.RuntimeCachePath), "server-agent-install-ledger.json")
}

// DiskDir is a configured storage/install directory (see sample.DiskDir).
type DiskDir = sample.DiskDir

// DiskDirs lists the configured storage/install directories, in a fixed kind
// order; unset ones are left out.
func (c Config) DiskDirs() []DiskDir {
	var dirs []DiskDir
	for _, d := range []DiskDir{
		{Kind: sample.DiskKindStorageBinaries, Path: c.StorageBinariesDir},
		{Kind: sample.DiskKindStorageModels, Path: c.StorageModelsDir},
		{Kind: sample.DiskKindInstallBinaries, Path: c.InstallBinariesDir},
		{Kind: sample.DiskKindInstallModels, Path: c.InstallModelsDir},
		{Kind: sample.DiskKindStorageMirror, Path: c.MirrorDir},
	} {
		if d.Path != "" {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// validateDirOverlap refuses storage and install directories that overlap.
// Both roles keep per-job staging under <dir>/.staging and each
// one's first-document sweep removes every entry there that is not one of its
// own jobs, so a storage dir and an install dir must never be equal or nested
// in each other. Within one role equal dirs are fine (the role sweeps both
// dirs with one job-id set), but a strictly nested pair is refused: the inner
// dir (and its .staging) would lie inside the outer one's managed tree, or
// even inside the outer's .staging, which the outer's sweep removes. The
// mirror dir is a role of its own with one dir: the mirror store owns its
// whole tree, so it must not equal or nest with any storage or install dir.
func (c Config) validateDirOverlap() error {
	type dir struct{ key, value, role string }
	dirs := []dir{
		{"storage_binaries_dir", c.StorageBinariesDir, "storage"},
		{"storage_models_dir", c.StorageModelsDir, "storage"},
		{"install_binaries_dir", c.InstallBinariesDir, "install"},
		{"install_models_dir", c.InstallModelsDir, "install"},
		{"mirror_dir", c.MirrorDir, "mirror"},
	}
	for i := 0; i < len(dirs); i++ {
		for k := i + 1; k < len(dirs); k++ {
			a, b := dirs[i], dirs[k]
			if a.value == "" || b.value == "" {
				continue
			}
			na, nb := normalizeDir(a.value), normalizeDir(b.value)
			equal := na == nb
			nested := dirWithin(na, nb) || dirWithin(nb, na)
			switch {
			case a.role != b.role && equal:
				return fmt.Errorf("%s and %s must not be the same directory (%q): storage, install and mirror directories must not overlap", a.key, b.key, a.value)
			case nested:
				return fmt.Errorf("%s (%q) and %s (%q) must not be nested in each other: storage, install and mirror directories must not overlap", a.key, a.value, b.key, b.value)
			}
		}
	}
	return nil
}

// validateLedgerPath refuses an install ledger path inside an install or
// storage directory: a file dropped there (by a package, or through the
// storage server) could forge the ledger that decides what may run. The error
// names the setting, never a path.
func (c Config) validateLedgerPath() error {
	if c.InstallConfigured() && c.RuntimeCachePath != "" && !filepath.IsAbs(c.InstallLedgerPath()) {
		// A relative path cannot be compared with the (absolute) directories.
		return fmt.Errorf("install ledger path (derived from runtime_cache) must be absolute when an install directory is configured: set runtime_cache to an absolute path")
	}
	ledger := normalizeDir(c.InstallLedgerPath())
	for _, d := range []struct{ key, value string }{
		{"install_binaries_dir", c.InstallBinariesDir},
		{"install_models_dir", c.InstallModelsDir},
		{"storage_binaries_dir", c.StorageBinariesDir},
		{"storage_models_dir", c.StorageModelsDir},
		{"mirror_dir", c.MirrorDir},
	} {
		if d.value != "" && dirWithin(ledger, normalizeDir(d.value)) {
			return fmt.Errorf("install ledger path (derived from runtime_cache) lies inside %s: keep runtime_cache outside the install, storage and mirror directories", d.key)
		}
	}
	return nil
}

// normalizeDir cleans p and folds case on the platforms whose default file
// systems are case-insensitive (Windows, macOS).
func normalizeDir(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		p = strings.ToLower(p)
	}
	return p
}

// dirWithin reports whether inner lies strictly below outer (both
// normalised).
func dirWithin(inner, outer string) bool {
	if inner == outer {
		return false
	}
	prefix := outer
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(inner, prefix)
}

// Validate ensures the required fields are present and well-formed.
func (c Config) Validate() error {
	if c.GatewayURL == "" {
		return fmt.Errorf("gateway URL is required")
	}
	if c.Token == "" {
		return fmt.Errorf("agent token is required")
	}
	if _, err := agentkey.Parse(c.AgentKey); err != nil {
		return err
	}
	if c.Interval <= 0 {
		return fmt.Errorf("interval must be greater than zero")
	}
	for _, d := range []struct{ key, value string }{
		{"storage_binaries_dir", c.StorageBinariesDir},
		{"storage_models_dir", c.StorageModelsDir},
		{"install_binaries_dir", c.InstallBinariesDir},
		{"install_models_dir", c.InstallModelsDir},
		{"mirror_dir", c.MirrorDir},
		{"mirror_tool_uv", c.MirrorToolUV},
		{"mirror_tool_apt_get", c.MirrorToolAptGet},
	} {
		if d.value != "" && !filepath.IsAbs(d.value) {
			return fmt.Errorf("%s must be an absolute path, got %q", d.key, d.value)
		}
	}
	if c.MirrorConfigured() && !c.StorageConfigured() {
		return fmt.Errorf("mirror_dir needs storage_binaries_dir or storage_models_dir: the mirror is served by the storage server")
	}
	if err := c.validateDirOverlap(); err != nil {
		return err
	}
	if err := c.validateLedgerPath(); err != nil {
		return err
	}
	if err := c.validateWSLInstall(); err != nil {
		return err
	}
	// The port and concurrency ranges are enforced when a storage directory is
	// configured, or whenever a non-zero value is out of range (Load
	// substitutes the defaults for absent values, so a zero here comes only
	// from a hand-built Config that does not use the role).
	if c.StorageConfigured() || c.StorageListenPort != 0 {
		if c.StorageListenPort < 1 || c.StorageListenPort > 65535 {
			return fmt.Errorf("storage_listen_port must be 1..65535, got %d", c.StorageListenPort)
		}
	}
	if c.StorageConfigured() || c.InstallConfigured() || c.StorageMaxConcurrentTransfers != 0 {
		if c.StorageMaxConcurrentTransfers < 1 || c.StorageMaxConcurrentTransfers > 16 {
			return fmt.Errorf("storage_max_concurrent_transfers must be 1..16, got %d", c.StorageMaxConcurrentTransfers)
		}
	}
	if c.StorageMaxTransferMbps < 0 {
		return fmt.Errorf("storage_max_transfer_mbps must be >= 0, got %d", c.StorageMaxTransferMbps)
	}
	if c.MirrorMaxBytes < 0 {
		return fmt.Errorf("mirror_max_bytes must be >= 0, got %d", c.MirrorMaxBytes)
	}
	// Like the storage port: enforced while the client is on, or whenever
	// a non-zero value is out of range (Load defaults an absent value).
	if c.MirrorClient || c.MirrorClientPort != 0 {
		if c.MirrorClientPort < 1024 || c.MirrorClientPort > 65535 {
			return fmt.Errorf("mirror_client_port must be 1024..65535, got %d", c.MirrorClientPort)
		}
	}
	if c.MirrorClient || c.MirrorClientOCIBasePort != 0 {
		if c.MirrorClientOCIBasePort < 1024 || c.MirrorClientOCIBasePort > 65535 {
			return fmt.Errorf("mirror_client_oci_base_port must be 1024..65535, got %d", c.MirrorClientOCIBasePort)
		}
	}
	if c.StorageHFTokenEnv != "" && !storageHFTokenEnvRE.MatchString(c.StorageHFTokenEnv) {
		return fmt.Errorf("storage_hf_token_env must be an environment variable name ([A-Za-z_][A-Za-z0-9_]*), got %q", c.StorageHFTokenEnv)
	}
	// An empty endpoint means the default (Load fills it in).
	if c.StorageHFEndpoint != "" {
		hf, err := url.Parse(c.StorageHFEndpoint)
		// The value is never echoed: it may carry credentials.
		if err != nil || (hf.Scheme != "http" && hf.Scheme != "https") || hf.Host == "" ||
			hf.User != nil || hf.RawQuery != "" || hf.ForceQuery || hf.Fragment != "" {
			return fmt.Errorf("storage_hf_endpoint must be an absolute http(s) URL without credentials, query or fragment")
		}
	}
	u, err := url.Parse(c.GatewayURL)
	if err != nil {
		return fmt.Errorf("invalid gateway URL %q: %w", c.GatewayURL, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("gateway URL must be an absolute http or https URL: %q", c.GatewayURL)
	}
	if c.Transport != TransportPost && c.Transport != TransportWebSocket {
		return fmt.Errorf("transport must be %q or %q, got %q", TransportPost, TransportWebSocket, c.Transport)
	}
	switch c.CertMode {
	case CertModeOff:
		// A stray cert_dir/cert_reload_command left over from an unused
		// certificate stanza is inert here — it must NOT fail startup and take
		// down all telemetry with it. Warn once and move on.
		if c.CertDir != "" || c.CertReloadCommand != "" {
			slog.Warn("cert_dir/cert_reload_command set but cert_mode=off; ignoring")
		}
	case CertModeFiles:
		if c.CertDir == "" {
			return fmt.Errorf("cert-dir is required when cert-mode is %q", CertModeFiles)
		}
	case CertModeProxy:
		if c.CertDir == "" {
			return fmt.Errorf("cert-dir is required when cert-mode is %q", CertModeProxy)
		}
	default:
		return fmt.Errorf("cert-mode must be %q, %q, or %q, got %q", CertModeOff, CertModeFiles, CertModeProxy, c.CertMode)
	}
	// An empty mode is treated as CertProxyRoutesModeFallback: Load() always
	// defaults it before reaching here, but a Config built directly (e.g. in
	// tests, or a zero-value Config from before this field existed) must
	// still validate byte-neutrally rather than fail on a field it never set.
	proxyRoutesMode := c.CertProxyRoutesMode
	if proxyRoutesMode == "" {
		proxyRoutesMode = CertProxyRoutesModeFallback
	}
	if proxyRoutesMode != CertProxyRoutesModeFallback && proxyRoutesMode != CertProxyRoutesModeOverride {
		return fmt.Errorf("cert-proxy-routes-mode must be %q or %q, got %q", CertProxyRoutesModeFallback, CertProxyRoutesModeOverride, c.CertProxyRoutesMode)
	}
	for i, r := range c.CertProxyRoutes {
		if r.Listen < 1 || r.Listen > 65535 {
			return fmt.Errorf("cert_proxy_routes[%d].listen must be between 1 and 65535, got %d", i, r.Listen)
		}
		u, err := url.Parse(r.Upstream)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.Port() == "" {
			return fmt.Errorf("cert_proxy_routes[%d].upstream must be an absolute http(s) URL with host:port, got %q", i, r.Upstream)
		}
	}
	// An empty source is treated as RuntimeSourceGateway: Load() always
	// defaults it before reaching here, but a Config built directly (e.g. in
	// tests) must still validate byte-neutrally rather than fail on a field
	// it never set.
	runtimeSource := c.RuntimeSource
	if runtimeSource == "" {
		runtimeSource = RuntimeSourceGateway
	}
	switch runtimeSource {
	case RuntimeSourceGateway:
		// No further requirement.
	case RuntimeSourceFile:
		if c.RuntimeConfigPath == "" {
			return fmt.Errorf("runtime-config is required when runtime-source is %q", RuntimeSourceFile)
		}
	default:
		return fmt.Errorf("runtime-source must be %q or %q, got %q", RuntimeSourceGateway, RuntimeSourceFile, c.RuntimeSource)
	}
	return nil
}

// envBool interprets an env string as a boolean (true/1/yes/on → true).
func envBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

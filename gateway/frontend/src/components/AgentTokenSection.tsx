// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, IconButton, Paper, Typography } from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import type { AgentBinaryEntry, AgentConfigMaterial, PortalServer } from '../api';
import type { Translation, PortalApi } from './shared/types';
import { formatPortalError, formatDate } from './shared/format';
import { Panel } from './shared/Panel';
import { CurlRow } from './shared/CurlRow';
import { targetKey, targetLabel } from './shared/downloadTargets';
import { SecretReveal } from './shared/SecretReveal';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';
import { useToast } from './shared/ToastProvider';
import { useResource } from './shared/useResource';
import { useLatestFetch } from './shared/useLatestFetch';

// Seeded into the "Custom" seconds input when the server has no override yet;
// the actual custom value replaces it once loaded. 0 is never a valid custom
// value (0 means "follow the system setting").
const defaultCustomAgentPresenceTimeoutSeconds = 30;

// curl command builder (pure).
function curlCommand(base: string, token: string, b: { os: string; arch: string }) {
  const url = `${base}/api/agent/v1/download/${targetKey(b)}`;
  if (b.os === 'windows')
    return `curl -fL -H "Authorization: Bearer ${token}" ${url} -o server-agent.exe`;
  return `curl -fL -H "Authorization: Bearer ${token}" ${url} -o server-agent && chmod +x server-agent`;
}

// The agent's default runtime_wsl_exe on Windows, as buildServerAgentConfig's
// comment names it: kept raw here so the template carries no escaped backslash.
const DEFAULT_WINDOWS_WSL_EXE = String.raw`C:\Program Files\WSL\wsl.exe`;

// newAgentKey returns 32 random bytes as 64 lowercase hex characters: the
// agent_key written into every downloaded config. It is generated in the
// browser and never sent to the gateway.
function newAgentKey(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(32));
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
}

// The Windows path named in the generated config's WSL comment; String.raw keeps
// the single backslash without an escape inside the big template below.
const WSL_CONFIG_PATH = String.raw`%UserProfile%\.wslconfig`;

// buildServerAgentConfig produces a ready-to-use, ANNOTATED server-agent.json:
// gateway_url + token filled in and every other key pre-set to the agent's own
// default, each preceded by an English comment explaining it. Output is JSONC — the
// agent's config loader strips whole-line `//` comments before parsing (see
// server-agent/internal/config/config.go stripJSONLineComments). The comments are
// the operator's primary documentation for this file: whoever clicks Download
// reads nothing else before starting the agent, so every key states what its
// value does AND what its empty value means — which differs per key, and is the
// point (an empty runtime_allowed_binaries starts NOTHING; an empty
// runtime_allowed_dirs accepts ANY work_dir).
//
// One template, duplicated unavoidably (two languages, two Go modules): the Go
// backend's buildAgentConfigJSON serves the same document over
// /api/agent/v1/download/config — its curl sits one row above this file's
// download button, so a key missing here is a visible disagreement on one
// screen — server-agent's fileConfig defines what the agent will actually read,
// and the server-agent README documents it for the operator.
//
// Both PRODUCING copies are now held to one generated golden,
// server-agent/testdata/server-agent.config.jsonc, byte for byte (this side in
// AgentTokenSection.test.tsx, the Go side in
// TestBuildAgentConfigJSONMatchesSharedGolden), and that golden's key set is
// checked against every json tag on fileConfig by reflection. Before that, each
// side pinned only its OWN key set and neither test could see the other
// template — which is how this copy came to carry a comment about five runtime
// settings while emitting none of them. Change this function and the golden
// test fails until the Go copy and the golden are updated to match.
export function buildServerAgentConfig(
  config: AgentConfigMaterial,
  token: string,
  agentKey: string,
): string {
  return `{
  // The gateway base URL the agent sends telemetry to (origin only, no path).
  // Required. Example: https://gateway.example.com. Under a NetBird-only
  // restriction, use the gateway's mesh URL here instead.
  "gateway_url": ${JSON.stringify(config.gateway_url)},

  // The per-server agent bearer token, shown once when generated in the portal.
  // It identifies this server to the gateway. Required. Keep this file private
  // (e.g. chmod 600) because it holds the token.
  "token": ${JSON.stringify(token)},

  // A random local secret (64 hex characters = 32 bytes) generated with this
  // file. The agent derives per-purpose subkeys from it; it never leaves this
  // host and is never sent to the gateway. Keep this file private. Empty
  // disables the features that need it.
  "agent_key": ${JSON.stringify(agentKey)},

  // Telemetry transport: "websocket" (default; one persistent connection, cheap
  // for high-frequency sending) or "post" (one HTTP POST per sample).
  "transport": "websocket",

  // Collection cadence as a Go duration, e.g. "500ms", "1s", "5s". Clamped up to
  // a 250ms floor. Default "1s".
  "interval": "1s",

  // POST-mode re-send cadence for the static hardware inventory (self-heals a
  // gateway restart). Floored at "1m"; ignored under the websocket transport.
  // Default "30m".
  "system_report_interval": "30m",

  // Optional inference /metrics (Prometheus) URL to scrape for active/queued
  // request counts. Empty disables it.
  "metrics_url": "",

  // Optional endpoint polled each cycle for currently-loaded models, e.g.
  // "/running" for llama-swap, "/props" for llama.cpp, "/v1/models" for vLLM.
  // Empty disables it.
  "model_status_url": "",

  // How to parse model_status_url: "openai" | "llama_swap" | "llama_cpp" |
  // "litellm" | "" or "auto" (tolerant union of all shapes). Empty = auto.
  "model_status_format": "",

  // Optional LibreHardwareMonitor Remote Web Server /data.json URL for CPU (and
  // best-effort system) power watts. Empty disables it.
  "lhm_url": "",

  // Optional powercap root for CPU power, e.g. a Proxmox hostpower virtiofs
  // mount carrying this VM's share of the host CPU package power. Read on
  // Linux and Windows (Windows: the virtiofs drive root, e.g. drive Z);
  // ignored on macOS. Empty = /sys/class/powercap on Linux, off on Windows.
  "powercap_root": "",

  // Optional hostpower HTTP endpoint on the Proxmox host (e.g.
  // http://<host>:9873). Empty disables it. Without a token the host
  // identifies this VM by its network port (MAC mode).
  "hostpower_url": "",

  // Optional per-VM token for the hostpower HTTP endpoint (token mode).
  // Create it on the host with: server-agent hostpower token create <vmid>
  "hostpower_token": "",

  // Optional SHA-256 fingerprint of the hostpower TLS certificate, used
  // with an https:// hostpower_url. Print it on the host with:
  // server-agent hostpower tls fingerprint
  "hostpower_tls_fingerprint": "",

  // Unix socket of the privileged "server-agent helper" (Linux only), which
  // lets an agent that does not run as root report CPU/system watts and
  // memory modules like a root agent. Empty = /run/op-agent-helper/agent.sock
  // on Linux; "off" disables it. Ignored on macOS and Windows.
  "helper_socket": "",

  // Certificate installation mode: "off" (default, never fetch a certificate),
  // "files" (write fullchain/cert/chain/ca/privkey into cert_dir and run
  // cert_reload_command on change), or "proxy" (everything "files" does, and
  // additionally runs the agent-side TLS-terminating reverse proxy: it serves
  // the routes the gateway publishes -- merged with cert_proxy_routes below --
  // with the installed leaf). cert_dir is required when this is not "off".
  "cert_mode": "off",

  // Directory certificate files are written to. Required when cert_mode is not
  // "off".
  "cert_dir": "",

  // Local command run after a changed certificate is fully installed on disk.
  // This value comes ONLY from this local file -- the gateway can never deliver
  // a command to run. On Windows, keep the value quote-free (no embedded quotes).
  "cert_reload_command": "",

  // Certificate poll cadence as a Go duration, e.g. "15m". Empty or "0"/"0s" means
  // automatic (websocket transport polls every 6h, post every 15m). A configured
  // positive value below "1m" is clamped up to "1m".
  "cert_poll_interval": "",

  // Local routes for the cert_mode "proxy" listener, each an object
  // {"listen": <port>, "upstream": "http://host:port"}. Config-file only: no
  // env var, no flag. Empty (the default) means the agent serves only the
  // routes the gateway publishes. Ignored unless cert_mode is "proxy".
  "cert_proxy_routes": [],

  // How a cert_proxy_routes entry is merged with a gateway-published route on
  // the SAME listen port: "fallback" (the default; the local route fills only
  // a port the gateway did not publish) or "override" (the local route wins).
  // Empty resolves to "fallback".
  "cert_proxy_routes_mode": "fallback",

  // Optional operator-managed CA bundle. Generated configs leave this empty;
  // the agent never writes this file.
  "ca_file": ${JSON.stringify(config.ca_file)},

  // Optional agent-managed CA cache, relative to this config file when not
  // absolute. Self-signed gateway configs use "server-agent-ca.pem".
  "ca_cache_file": ${JSON.stringify(config.ca_cache_file)},

  // Optional inline CA bootstrap bundle. Present only when the gateway's
  // currently served leaf is signed by the internal CA.
  "ca_pem": ${JSON.stringify(config.ca_pem)},

  // Where the agent-managed model runtime's launch specs come from: "gateway"
  // (the default -- fetched from the portal-maintained runtime-config
  // endpoint) or "file" (read from runtime_config below and reported upward
  // read-only, so the portal shows them but cannot change them).
  "runtime_source": "gateway",

  // Path to the local runtime-config JSON file. REQUIRED when runtime_source
  // is "file"; never read otherwise. Relative to this config file when not
  // absolute.
  "runtime_config": "",

  // Absolute paths a launch spec's "binary" must match EXACTLY -- compared
  // byte for byte, so spell each one as the spec does:
  // "/opt/llama/llama-server" on POSIX, "C:/llama/llama-server.exe" on
  // Windows (forward slashes; a backslash would need JSON escaping).
  // EMPTY (the default) MEANS NOTHING MAY START -- a deliberate hard refusal,
  // not a permissive default: every spec reports not_permitted until its
  // binary is listed here. Comes ONLY from this local file, and it is the
  // operator's half of the contract: the gateway decides when and how a model
  // process runs, this list decides whether it may run at all.
  // A binary INSIDE a WSL2 distro is an entry of the form
  // wsl://<distro>/<absolute Linux path>, for example
  // "wsl://Ubuntu-24.04/home/ai/vllm-env/bin/vllm" (lowercase scheme, forward
  // slashes). Such an entry permits only specs that run in that distro, and
  // native specs ignore it. A malformed one permits nothing and is reported
  // in the agent log at startup.
  "runtime_allowed_binaries": [],

  // Permitted "work_dir" prefixes for launch specs. Empty (the default) means
  // ANY work_dir is accepted -- deliberately the inverse of the list above,
  // so an operator who does not care need not enumerate the filesystem. A
  // spec that sets no work_dir runs in the directory its binary lives in
  // (which is on the allowlist above, so it is trusted), whether or not this
  // list is set. A bare entry, or a trailing "/*" ("/srv/models" and
  // "/srv/models/*" are the same), permits that directory and its whole
  // subtree; it is not a glob. Containment is a lexical path-prefix check that
  // does not resolve symlinks: defense in depth, not the boundary.
  // An entry of the form wsl://<distro>/<absolute Linux path> (for example
  // "wsl://Ubuntu-24.04/srv/models/*") bounds the work_dir of WSL specs in
  // that distro only; with no entry for a distro, any absolute work_dir is
  // accepted there, unless runtime_allow_binary_dirs below restricts it to the
  // binary directories or a malformed wsl: entry in this list keeps WSL
  // work_dir containment on (then only well-formed entries permit one).
  "runtime_allowed_dirs": [],

  // Directories, besides a runtime spec's own \${CONFIG_DIR}, from which the
  // agent may tail the log files that spec declares (log_files) for the
  // portal's runtime log dialog. Empty (the default) means ONLY the spec's own
  // \${CONFIG_DIR} -- fail closed, deliberately the inverse of
  // runtime_allowed_dirs above (empty there means ANY work_dir), which is why
  // that list is not reused. Comes ONLY from this local file (or
  // OP_AGENT_RUNTIME_ALLOWED_LOG_DIRS); the gateway can never widen it. A bare
  // entry, or a trailing "/*" ("/var/log/models" and "/var/log/models/*" are
  // the same), permits that directory and its whole subtree; it is not a
  // glob. wsl://<distro>/<absolute Linux path> entries name a WSL distro.
  "runtime_allowed_log_dirs": [],

  // When true, each runtime_allowed_binaries entry's PARENT directory is
  // treated as an allowed work_dir prefix WITHOUT listing it in
  // runtime_allowed_dirs above -- convenient when a model's work_dir sits
  // beside its binary. false (the default) leaves work_dir handling unchanged.
  // NOTE: turning this on while runtime_allowed_dirs is empty flips work_dir
  // from "any is accepted" to "only the binary directories and their subtrees"
  // (a spec that sets no work_dir still runs beside its binary either way).
  "runtime_allow_binary_dirs": false,

  // When true, a binary this agent installed itself through a verified copy
  // job may start without being listed in runtime_allowed_binaries -- but only
  // while every file of its package (the binary and its libraries) still
  // matches the hashes recorded at install time, checked before every start.
  // Takes effect only together with install_binaries_dir. false (the default)
  // permits nothing beyond runtime_allowed_binaries. Comes ONLY from this local
  // file (or OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES); the gateway can never
  // turn it on.
  "runtime_allow_installed_binaries": false,

  // Path of the wsl.exe the agent launches WSL2-hosted model processes through
  // (a launch spec whose execution mode is "wsl"). Empty (the default) means
  // ${DEFAULT_WINDOWS_WSL_EXE} on Windows and "WSL not configured"
  // elsewhere, in which case every WSL spec is refused. Comes ONLY from this
  // local file.
  "runtime_wsl_exe": "",

  // The distro user every WSL process runs as (wsl.exe -u). No default: empty
  // refuses every WSL spec. "root" is refused too -- the agent never hands a
  // gateway-supplied command line or environment to a root process.
  // WSL models also need networkingMode=mirrored under [wsl2] in the Windows
  // user's ${WSL_CONFIG_PATH} (then wsl --shutdown): the agent reaches
  // them at 127.0.0.1:<port> from Windows, and in a live test the default NAT
  // mode did not forward that port, so the spec stayed "starting" until its
  // startup timeout. See the server-agent README, "WSL2 workloads".
  "runtime_wsl_user": "",

  // Where the last known-good runtime-config document from the gateway is
  // cached, so the agent can start (and keep) model processes before its first
  // successful gateway contact. Empty (the default) means
  // "server-agent-runtime.cache.json" next to the agent binary; a relative
  // value is resolved beside this config file.
  "runtime_cache": "",

  // Base directory the agent writes the config files a model's runtime spec
  // asks for, one subdirectory per spec. This value comes ONLY from this local
  // file: the gateway supplies a file's relative name and content, never where
  // on this host it is written. Point it at a directory of your choosing to
  // keep these files out of the agent's own directory. Empty (the default)
  // means "server-agent-config-files" next to the agent binary; a relative
  // value is resolved beside this config file.
  "config_files_dir": "",

  // Bind host for the agent-managed model runtime's router port -- the port the
  // gateway sends inference requests to for a server_agent application. This
  // value comes ONLY from this local file: the gateway supplies the router's
  // PORT, never its bind host. Empty (the default) means derive one from the
  // mesh leaf installed in cert_dir, and ALL INTERFACES -- with a warning in
  // the agent log -- when there is none, which is what the empty cert_dir this
  // file ships with gives you. Set it explicitly (the mesh IP, or
  // "127.0.0.1") on any host that is not mesh-only.
  "runtime_router_bind": "",

  // How much of each managed model process's stdout+stderr this agent keeps
  // in memory, in BYTES, so an operator can read it AFTER the fact -- the
  // buffer belongs to the SPEC and outlives the process, so a crashed model's
  // output is still there when its log view is opened, and a restart appends
  // with a visible boundary marker instead of wiping the history. 0 (the
  // default) means 1048576 (1 MiB), enough for a full model startup plus its
  // context; anything below 65536 is raised to it. Kept in RAM only and NEVER
  // written to disk -- this content can include prompt text.
  "runtime_log_buffer_bytes": 0,

  // Ceiling on the SUM of those buffers across every spec, in BYTES, so a
  // server with twenty specs is not twenty times the number above. 0 (the
  // default) means 16777216 (16 MiB). It is a hard bound over every ring --
  // the process output and each declared log file have one of their own --
  // kept by dropping whole specs nobody is watching, least-recently-written
  // first. Raised to at least the number above plus 4 x 64 KiB.
  "runtime_log_buffer_total_bytes": 0,

  // Absolute directory for storage-server binaries. File or environment only
  // (OP_AGENT_STORAGE_BINARIES_DIR), no flag. Empty (the default) means not
  // configured. When set, this server keeps its catalog of binary packages
  // here (uploads and Hugging Face imports, plus their staging), serves them
  // to copy targets through the storage listener and deletes them on request;
  // its volume is also reported in the disk telemetry.
  "storage_binaries_dir": "",

  // Absolute directory for storage-server models. File or environment only
  // (OP_AGENT_STORAGE_MODELS_DIR), no flag. Empty (the default) means not
  // configured. Like storage_binaries_dir, for model packages.
  "storage_models_dir": "",

  // Absolute directory for installed binaries on this server. File or
  // environment only (OP_AGENT_INSTALL_BINARIES_DIR), no flag. Empty (the
  // default) means not configured. When set, binary packages copied from a
  // storage server are installed here (recorded in the install ledger next to
  // the runtime cache) and can be deleted through the portal; they run only
  // with runtime_allow_installed_binaries. Keep it writable by the agent's
  // account only. Its volume is also reported in the disk telemetry.
  "install_binaries_dir": "",

  // Absolute directory for installed models on this server. File or
  // environment only (OP_AGENT_INSTALL_MODELS_DIR), no flag. Empty (the
  // default) means not configured. Like install_binaries_dir, for model
  // packages copied from a storage server.
  "install_models_dir": "",

  // Run install scripts of binary packages. File or environment only
  // (OP_AGENT_INSTALL_ALLOW_SCRIPTS), no flag. false (the default) refuses
  // every package whose op-package.json names an install script. When true,
  // the script runs with sh at the package's final path, with a minimal
  // environment and network access, never as root (the agent refuses scripts
  // while it runs as uid 0, and never runs them natively on Windows). Needs
  // install_binaries_dir.
  "install_allow_scripts": false,

  // Upper bound for one install script's run, a Go duration. File or
  // environment only (OP_AGENT_INSTALL_SCRIPT_TIMEOUT), no flag. Empty means
  // the default 2h; valid 1m..24h (anything else fails startup). A script
  // still running then is killed and the install fails.
  "install_script_timeout": "2h",

  // Install roots inside WSL distros (Windows only), as
  // wsl://<distro>/<absolute Linux path> entries, at most one per distro.
  // File or environment only (OP_AGENT_INSTALL_WSL_ROOTS, comma-separated), no
  // flag. Empty (the default) means no WSL install target. Each root holds
  // binaries/, models/ and its own .staging/; a copy into it is pulled and
  // staged in the native install directory of its kind first, which must be
  // set. Needs runtime_wsl_exe, a runtime_wsl_user other than root and an
  // install_wsl_helpers entry for the distro.
  "install_wsl_roots": [],

  // The install helper per WSL install root's distro: the Linux build of this
  // agent inside the distro, as wsl://<distro>/<absolute Linux path>. File or
  // environment only (OP_AGENT_INSTALL_WSL_HELPERS, comma-separated), no flag.
  // Empty (the default) means none; every install_wsl_roots distro needs
  // exactly one, and every entry needs a root.
  "install_wsl_helpers": [],

  // Bind host of the storage-server listener. File or environment only
  // (OP_AGENT_STORAGE_LISTEN), no flag. Empty (the default) means the agent
  // derives it from its gateway-issued certificate, else all interfaces with
  // a warning (without a certificate only mesh or loopback peers are
  // accepted). Only used when storage_binaries_dir or storage_models_dir is
  // set.
  "storage_listen": "",

  // TCP port of the storage-server listener. File or environment only
  // (OP_AGENT_STORAGE_LISTEN_PORT), no flag. Default 8700 when absent; valid 1..65535 (an explicit 0 is
  // refused).
  "storage_listen_port": 8700,

  // NAME of the environment variable holding the Hugging Face access token
  // (never the token itself). File or environment only
  // (OP_AGENT_STORAGE_HF_TOKEN_ENV), no flag. Empty (the default) means no
  // token: only public repositories can be fetched.
  "storage_hf_token_env": "",

  // Hugging Face base URL used for storage downloads. File or environment only
  // (OP_AGENT_STORAGE_HF_ENDPOINT), no flag. Must be an absolute http(s) URL;
  // empty means the default https://huggingface.co.
  // Credentials, a query or a fragment in the URL are refused.
  "storage_hf_endpoint": "https://huggingface.co",

  // Maximum parallel storage transfers. File or environment only
  // (OP_AGENT_STORAGE_MAX_CONCURRENT_TRANSFERS), no flag. Default 2 when
  // absent; valid 1..16 (an explicit 0 is refused).
  "storage_max_concurrent_transfers": 2,

  // Aggregate rate cap for storage transfers in Mbit/s. File or environment
  // only (OP_AGENT_STORAGE_MAX_TRANSFER_MBPS), no flag. 0 (the default) means
  // unlimited.
  "storage_max_transfer_mbps": 0,

  // Absolute store directory of the storage mirror (pypi and other package
  // indexes for offline installs). File or environment only
  // (OP_AGENT_MIRROR_DIR), no flag. Empty (the default) means this server
  // serves no mirror. Needs storage_binaries_dir or storage_models_dir, and
  // must not be, contain or lie inside a storage or install directory. Its
  // volume is also reported in the disk telemetry.
  "mirror_dir": "",

  // Let the mirror fetch from the internet. File or environment only
  // (OP_AGENT_MIRROR_ALLOW_INTERNET), no flag. false (the default) serves
  // only what the store already holds, whatever the gateway says; the mirror
  // goes online only while this AND the gateway's internet setting are on.
  "mirror_allow_internet": false,

  // Local size cap of the mirror store in bytes. File or environment only
  // (OP_AGENT_MIRROR_MAX_BYTES), no flag. 0 (the default) means no local
  // cap (the gateway's retention cap still applies); negative is refused.
  "mirror_max_bytes": 0,

  // Absolute path of the uv binary pypi prefill runs. File or environment
  // only (OP_AGENT_MIRROR_TOOL_UV), no flag. Empty (the default) means none:
  // pypi prefill entries fail until it is set.
  "mirror_tool_uv": "",

  // Absolute path of the apt-get binary apt prefill runs; it counts only on
  // a Debian-family storage server. File or environment only
  // (OP_AGENT_MIRROR_TOOL_APT_GET), no flag. Empty (the default) means none:
  // apt prefill entries fail until it is set.
  "mirror_tool_apt_get": "",

  // Run the mirror client: a local forwarder that routes pip and uv to the
  // storage servers' mirror. File or environment only
  // (OP_AGENT_MIRROR_CLIENT), no flag. false (the default) means no
  // forwarder and no generated client config on this server.
  "mirror_client": false,

  // Port of the mirror client's forwarder, which listens on loopback and,
  // with container access, also on the docker0 bridge. File or environment
  // only (OP_AGENT_MIRROR_CLIENT_PORT), no flag. Default 7480 when absent;
  // valid 1024..65535 (anything else, an explicit 0 included, is refused).
  "mirror_client_port": 7480,

  // First port of the mirror client's per-source OCI listeners: an oci source
  // with a port offset listens on 127.0.0.1 (and, with container access, the
  // docker0 bridge) at this port plus its offset, as a registry mirror for
  // docker. File or environment only (OP_AGENT_MIRROR_CLIENT_OCI_BASE_PORT),
  // no flag. Default 7481 when absent; valid 1024..65535 (anything else, an
  // explicit 0 included, is refused). A source whose port equals
  // mirror_client_port is reported down, not refused.
  "mirror_client_oci_base_port": 7481,

  // Skip TLS certificate verification. Self-signed dev gateways only. Default false.
  "tls_insecure": false,

  // Verbose mode: emit detailed debug logs to stderr. Default false.
  "verbose": false
}
`;
}

// configCurlCommand downloads a ready-to-use server-agent.json via the agent-token
// endpoint. The backend fills token from the bearer + gateway_url from runtime
// state, so the saved file needs no manual editing (when a real token is used).
// A local Blob already carries the Self-Signed bootstrap CA; curl must establish
// HTTPS before it can download that file and therefore requires existing trust.
// Deliberately never add an insecure curl flag here.
function configCurlCommand(base: string, token: string) {
  return `curl -fL -H "Authorization: Bearer ${token}" ${base}/api/agent/v1/download/config -o server-agent.json`;
}

// CurlRow renders a copyable curl command: the command in a horizontally-scrolling
// <pre> (so a long line never overflows the page) plus a copy button beside it.
export function AgentTokenSection({
  t,
  api,
  server,
}: Readonly<{
  t: Translation;
  api: Pick<
    PortalApi,
    | 'agentBinaries'
    | 'agentPresenceTimeout'
    | 'agentTokenStatus'
    | 'downloadAgentBinary'
    | 'generateAgentToken'
    | 'revokeAgentToken'
    | 'updateServer'
  >;
  server: PortalServer;
}>) {
  const {
    data: status,
    setData: setStatus,
    loading,
    error,
  } = useResource(() => api.agentTokenStatus(server.id), [api, server.id, t], t);
  const { showError, showSuccess } = useToast();
  const [revealed, setRevealed] = useState('');
  const [busy, setBusy] = useState(false);
  const [confirmOpen, setConfirmOpen] = useState(false);
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);

  // Per-server agent-presence-timeout override: "default" (0, follow the
  // system-wide setting) or "custom" (a fixed value). Mirrors the per-application
  // health-check-interval Default/Custom UI.
  const [presenceMode, setPresenceMode] = useState<'default' | 'custom'>(
    server.agent_presence_timeout_seconds > 0 ? 'custom' : 'default',
  );
  const [presenceSeconds, setPresenceSeconds] = useState(
    server.agent_presence_timeout_seconds > 0
      ? server.agent_presence_timeout_seconds
      : defaultCustomAgentPresenceTimeoutSeconds,
  );
  const presenceTimeoutFetch = useLatestFetch(() => api.agentPresenceTimeout(), [api]);
  const systemAgentPresenceTimeout = presenceTimeoutFetch.data?.seconds ?? null;
  const [presenceBusy, setPresenceBusy] = useState(false);

  // Agent-binary manifest for the download section + the reveal dialog's live
  // curl command. Loaded once on mount; a load failure just hides the download
  // section (binaries === null) — never blocks the token flows above.
  const binariesFetch = useLatestFetch(() => api.agentBinaries(), [api]);
  const binaries = binariesFetch.data;
  const [selectedTarget, setSelectedTarget] = useState('');
  useEffect(() => {
    if (binaries?.binaries[0]) setSelectedTarget(targetKey(binaries.binaries[0]));
  }, [binaries]);
  const base = binaries?.agent_download_base || window.location.origin;
  const configDownloadBase = status?.agent_download_base || window.location.origin;
  const selectedBinary =
    binaries?.binaries.find((b) => targetKey(b) === selectedTarget) ?? binaries?.binaries[0];
  // On macOS the terminal command leads (curl sets no quarantine attribute, a
  // browser download is blocked by Gatekeeper), so it is built once and placed
  // before or after the download list depending on the target.
  const curlBlock = selectedBinary && (
    <Box sx={{ mt: 1 }}>
      <CurlRow
        command={curlCommand(base, '<AGENT_TOKEN>', selectedBinary)}
        copyLabel={t.agentDownloadCopyCurl}
        testId="agent-curl-generic"
      />
      {selectedBinary.os === 'darwin' && (
        <Typography variant="caption" color="text.secondary">
          {t.macGatekeeperHint(selectedBinary.filename)}
        </Typography>
      )}
    </Box>
  );
  async function download(b: AgentBinaryEntry) {
    try {
      const blob = await api.downloadAgentBinary(targetKey(b));
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = b.filename;
      a.click();
      setTimeout(() => URL.revokeObjectURL(url), 0);
    } catch (err) {
      showError(formatPortalError(err, t));
    }
  }
  // Download a ready-to-use server-agent.json (defaults pre-filled). In the reveal
  // dialog `token` is the real secret; in the persistent section it is the
  // <AGENT_TOKEN> placeholder.
  function downloadConfig(token: string) {
    if (!status?.config) return;
    const blob = new Blob([buildServerAgentConfig(status.config, token, newAgentKey())], {
      type: 'application/json',
    });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = 'server-agent.json';
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 0);
  }

  // Reset the local mode/value when navigating to a different server (or when
  // the server's stored override changes underneath us).
  useEffect(() => {
    setPresenceMode(server.agent_presence_timeout_seconds > 0 ? 'custom' : 'default');
    setPresenceSeconds(
      server.agent_presence_timeout_seconds > 0
        ? server.agent_presence_timeout_seconds
        : defaultCustomAgentPresenceTimeoutSeconds,
    );
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [server.id, server.agent_presence_timeout_seconds]);

  async function savePresenceTimeout() {
    setPresenceBusy(true);
    try {
      await api.updateServer(server.id, {
        agent_presence_timeout_seconds: presenceMode === 'custom' ? presenceSeconds : 0,
      });
      showSuccess(t.serverAgentPresenceTimeoutSaved);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setPresenceBusy(false);
    }
  }

  async function generate() {
    setBusy(true);
    try {
      const resp = await api.generateAgentToken(server.id);
      setRevealed(resp.secret);
      setStatus(resp.token);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }
  async function confirmRevoke() {
    setConfirmOpen(false);
    setBusy(true);
    try {
      await api.revokeAgentToken(server.id);
      setRevealed('');
      setStatus((current) => (current ? { ...current, exists: false } : current));
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  const exists = status?.exists ?? false;
  return (
    <Panel titleId="agent-token-heading" title={t.agentToken} subtitle={t.agentTokenIntro}>
      {loading && <Typography component="p">{t.loading}</Typography>}
      {!loading && !exists && <Typography component="p">{t.agentTokenNone}</Typography>}
      {!loading && exists && (
        <Typography component="p">
          {t.agentTokenPrefix}: <code>{status?.secret_prefix}</code> · {t.agentTokenLastUsed}:{' '}
          {formatDate(status?.last_used_at, t.agentTokenNever)}
        </Typography>
      )}
      <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: 1, mt: 2 }}>
        <Button variant="contained" type="button" disabled={busy} onClick={generate}>
          {exists ? t.agentTokenRotate : t.agentTokenGenerate}
        </Button>
        {exists && (
          <Button
            variant="outlined"
            type="button"
            disabled={busy}
            onClick={() => setConfirmOpen(true)}
          >
            {t.agentTokenRevoke}
          </Button>
        )}
      </Box>
      {revealed && (
        <>
          <SecretReveal title={t.agentTokenReveal}>
            <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, flexWrap: 'wrap' }}>
              <code>{revealed}</code>
              <IconButton
                size="small"
                aria-label={t.agentTokenCopy}
                onClick={() => navigator.clipboard?.writeText(revealed)}
              >
                <ContentCopyIcon fontSize="small" />
              </IconButton>
            </Box>
            <p>
              {t.agentTokenEndpointHint} <code>/api/agent/v1/telemetry</code>
            </p>
          </SecretReveal>
          {(status?.config || (binaries && selectedBinary)) && (
            <Paper
              variant="outlined"
              sx={{ mt: 2, p: 2, display: 'grid', gridTemplateColumns: 'minmax(0, 1fr)', gap: 1 }}
            >
              {binaries && selectedBinary && (
                <>
                  <SelectField
                    id="agent-reveal-system"
                    label={t.agentDownloadSelectSystem}
                    value={selectedTarget}
                    onChange={(e) => setSelectedTarget(e.target.value)}
                  >
                    {binaries.binaries.map((b) => (
                      <option key={targetKey(b)} value={targetKey(b)}>
                        {targetLabel(b)}
                      </option>
                    ))}
                  </SelectField>
                  <CurlRow
                    command={curlCommand(base, revealed, selectedBinary)}
                    copyLabel={t.agentDownloadCopyCurl}
                    testId="agent-curl"
                  />
                  {binaries.agent_download_base && (
                    <Typography variant="caption" color="text.secondary">
                      {t.agentDownloadMeshNote}
                    </Typography>
                  )}
                </>
              )}
              {status?.config && (
                <>
                  <Box>
                    <Button
                      size="small"
                      variant="outlined"
                      onClick={() => downloadConfig(revealed)}
                    >
                      {t.agentDownloadConfig}
                    </Button>
                  </Box>
                  <CurlRow
                    command={configCurlCommand(configDownloadBase, revealed)}
                    copyLabel={t.agentDownloadCopyCurl}
                  />
                </>
              )}
            </Paper>
          )}
        </>
      )}
      <ConfirmDialog
        open={confirmOpen}
        title={t.agentTokenRevokeConfirm}
        confirmLabel={t.agentTokenRevoke}
        cancelLabel={t.serverActionCancel}
        onConfirm={confirmRevoke}
        onCancel={() => setConfirmOpen(false)}
      />
      <Box sx={{ mt: 3, pt: 3, borderTop: 1, borderColor: 'divider' }}>
        <SelectField
          id="agent-presence-timeout-mode"
          label={t.serverAgentPresenceTimeoutLabel}
          value={presenceMode}
          onChange={(event) => setPresenceMode(event.target.value as 'default' | 'custom')}
        >
          <option value="default">{t.serverAgentPresenceTimeoutDefault}</option>
          <option value="custom">{t.serverAgentPresenceTimeoutCustom}</option>
        </SelectField>
        {presenceMode === 'custom' ? (
          <Field
            id="agent-presence-timeout-seconds"
            label={t.serverAgentPresenceTimeoutSecondsLabel}
            type="number"
            value={String(presenceSeconds)}
            onChange={(event) =>
              setPresenceSeconds(event.target.value === '' ? 0 : Number(event.target.value))
            }
            inputProps={{ min: 3, max: 3600, step: 1 }}
            sx={{ mt: 2 }}
          />
        ) : (
          <Typography variant="caption" component="p" sx={{ mt: 1, color: 'text.secondary' }}>
            {t.serverAgentPresenceTimeoutNote}
            {systemAgentPresenceTimeout !== null &&
              ` (${t.serverAgentPresenceTimeoutCurrent}: ${systemAgentPresenceTimeout} s)`}
          </Typography>
        )}
        <Box sx={{ mt: 2 }}>
          <Button
            variant="outlined"
            type="button"
            disabled={presenceBusy}
            onClick={savePresenceTimeout}
          >
            {t.save}
          </Button>
        </Box>
      </Box>
      <Box sx={{ mt: 3, pt: 3, borderTop: 1, borderColor: 'divider' }}>
        <Typography component="h3" variant="subtitle1">
          {t.agentDownloadHeading}
        </Typography>
        {(!binaries || binaries.binaries.length === 0) && (
          <Typography variant="body2" color="text.secondary">
            {t.agentDownloadEmpty}
          </Typography>
        )}
        {binaries && binaries.binaries.length > 0 && (
          <>
            <Typography variant="caption" color="text.secondary">
              {t.agentDownloadVersion}: {binaries.agent_version} ·{' '}
              {formatDate(binaries.built_at, '')}
            </Typography>
            {selectedBinary?.os === 'darwin' && curlBlock}
            <Box sx={{ display: 'grid', gap: 1, mt: 1 }}>
              {binaries.binaries.map((b) => (
                <Box
                  key={targetKey(b)}
                  sx={{ display: 'flex', alignItems: 'center', gap: 2, flexWrap: 'wrap' }}
                >
                  <Typography sx={{ minWidth: 160 }}>{targetLabel(b)}</Typography>
                  <Typography variant="caption" color="text.secondary">
                    {b.filename}
                  </Typography>
                  <Typography variant="caption" color="text.secondary">
                    {Math.round(b.size / 1048576)} MB
                  </Typography>
                  <Button size="small" variant="outlined" onClick={() => download(b)}>
                    {t.agentDownloadButton}
                  </Button>
                  <Typography variant="caption" color="text.secondary" title={b.sha256}>
                    {t.agentDownloadChecksum}: {b.sha256.slice(0, 12)}…
                  </Typography>
                </Box>
              ))}
            </Box>
            {selectedBinary?.os !== 'darwin' && curlBlock}
          </>
        )}
        {status?.config && (
          <>
            <Box sx={{ mt: 1 }}>
              <Button
                size="small"
                variant="outlined"
                onClick={() => downloadConfig('<AGENT_TOKEN>')}
              >
                {t.agentDownloadConfig}
              </Button>
            </Box>
            <Box sx={{ mt: 1 }}>
              <CurlRow
                command={configCurlCommand(configDownloadBase, '<AGENT_TOKEN>')}
                copyLabel={t.agentDownloadCopyCurl}
              />
            </Box>
          </>
        )}
      </Box>
    </Panel>
  );
}

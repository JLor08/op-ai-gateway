# 8. Telemetry, Usage Analytics & Observability

How OP AI Gateway measures its serving fleet (host, GPU, power, temperature, hardware
inventory), attributes every inference request to a user/token/service/project with
cost and energy, and exposes both as live views plus operator-facing traces and logs.

## 8.1 Overview

Three largely independent data paths feed the portal's analytics surface:

| Path | Producer | Ingest | Storage | Live view |
|---|---|---|---|---|
| Server telemetry | `op-ai-server-agent` (`server-agent/internal/collector`) | `/api/agent/v1/telemetry`, `/api/agent/v1/system-report`, `/api/agent/v1/stream` | `server_telemetry`, `server_telemetry_samples`, `server_hardware`, `server_availability_samples` | Server Detail live charts (SSE), availability timeline |
| Usage & activity | The gateway's own request path (`internal/gateway`) | in-process (`usage.Recorder`/SQL store `Record`) | `usage_events` | Activity table + stats (SSE via `usage.Broker`) |
| Observability | `internal/tracing`, `internal/logbuffer` | in-process (slog + OTel SDK) | in-memory ring (+ optional OTLP export) | Logs view (SSE), OTLP backend |

All three are opt-in or self-limiting by design: tracing defaults to fully disabled
(every span dropped before it is built), payload capture is a separate explicit
opt-in (see the capture chapter), and the ServerAgent never reports anything that
identifies the physical machine (no serials, board/chassis UUIDs, or MAC
addresses). A hardware address leaves the host only as a keyed hash, the opaque
`id` of an entry in the sample's LAN interface list (§8.2.8), keyed with a
host-local secret the gateway never sees.

## 8.2 Server-Agent telemetry collection

`op-ai-server-agent` is a small, CGO-free, cross-platform binary
(`server-agent/main.go`) that runs next to an inference server (Ollama, llama.cpp,
vLLM) and reports what it observes. All collection lives behind narrow interfaces in
`server-agent/internal/collector` (`collector.go`): `HostCollector`, `GPUCollector`,
`PowerCollector`, `TempCollector`, `Scraper`. Composite collectors
(`multiPowerCollector`, `multiTempCollector`) chain an OS-native source with an
optional LibreHardwareMonitor (LHM) HTTP source, taking the first non-nil reading
per metric — CPU and system watts are resolved independently, so a native CPU
reading can coexist with an LHM-sourced system reading.

**VM CPU power share (Proxmox).** A KVM guest has no RAPL, so on a Proxmox VE host the optional `server-agent hostpower` mode reads the host's RAPL package domains (`/sys/class/powercap/intel-rapl:*`), `/proc/stat` and each VM's `qemu.slice/<vmid>.scope/cpu.stat`, and attributes the package energy delta to VMs by active CPU time with the idle floor included, so the sum of shares stays at or below the package. It publishes a per-VM synthetic `intel-rapl:0` tree (`name`, `energy_uj`, `max_energy_range_uj`) that is mounted into the guest over virtiofs and read by the guest agent's ordinary RAPL collector via `powercap_root`; the host ticks at 250 ms against the guest's 1 s sampling interval, and the virtiofs device runs with `cache=never` so the guest never reads a value older than the last host tick. `max_energy_range_uj` is `0`, so a counter that ever goes backwards reads as 0 J in the guest, never as a wraparound. If RAPL becomes unreadable while the host service runs, the counters freeze and guests on any transport report a measured 0 W, not `null`, which also pulls that server's rolling-minimum idle baseline down; if the service itself stops, virtiofs guests read the frozen file (0 W) while HTTP guests get a refused connection and report `null` (or fall through to LHM). It shows as a stopped `op-hostpower` unit and, for virtiofs, an `energy_uj` that no longer changes. The same counter also reaches Windows guests over a colon-free tree (`<vmid>/windows/intel-rapl_0`, read through `powercap_root` with the pattern `intel-rapl_*`) and, when `-listen` is set, Linux and Windows guests over `GET /v1/energy` (`{"vmid","energy_uj","max_energy_range_uj":0}`): in MAC mode the host identifies the VM by the `tap<vmid>i<n>` interface the connection's SYN entered (captured with an `AF_PACKET` socket) plus the VM config's MAC, in token mode by a per-VM bearer token whose SHA-256 is stored; the layer-2 man-in-the-middle case is out of scope and TLS is deferred ([ADR-116](../09-architecture-decisions.md#adr-116--hostpower-transports-a-colon-free-windows-virtiofs-tree-and-an-http-endpoint-that-identifies-the-vm-by-bridge-port-or-per-vm-token)). Setup is in the [agent README](../../../server-agent/README.md#linux-or-windows-guest-on-a-proxmox-ve-host); the original decision is [ADR-115](../09-architecture-decisions.md#adr-115--vm-cpu-power-via-a-host-attributed-synthetic-rapl-tree-over-virtiofs).

**Privileged helper (bare-metal Linux).** RAPL `energy_uj` and the SMBIOS table are root-only, but the agent starts gateway-supplied runtimes, so it is meant to run as an ordinary user. The optional root mode `server-agent helper` (package `internal/helper`) collects only: it serves `GET /v1/rapl` (every top-level `intel-rapl:N` zone, from a reading cached for 250 ms, stamped with its system-wide `CLOCK_MONOTONIC` read time `read_ns`) and `GET /v1/memory-modules` (the DIMMs, parsed once at startup with the same SMBIOS parser a root agent uses) as JSON over a Unix socket (default `/run/op-agent-helper/agent.sock`, directory `0750` and socket `0660`, both `root:<agent group>`), checks every connection with `SO_PEERCRED` so only the configured agent uid is served (root peers are denied too), limits the whole socket to 20 requests/s (burst 40) and starts no process and opens no network socket. Processes under the agent uid (the runtimes) can read it too; that is accepted, and the 250 ms cache keeps the PLATYPUS side channel coarse. An unprivileged agent picks it up through `helper_socket` (Linux default: that socket) as the `helper` power source and for the DIMM list; a root agent never asks it. Setup and the pending hardware acceptance are in the [agent README](../../../server-agent/README.md#privileged-helper-linux); the decision is [ADR-117](../09-architecture-decisions.md#adr-117--a-root-only-agent-helper-serves-rapl-counters-and-dimms-over-a-peer-checked-unix-socket-so-the-linux-agent-runs-unprivileged).

### 8.2.1 Host metrics

`server-agent/internal/collector/host.go` reads gopsutil (`cpu`, `load`, `mem`,
`net`) once per tick: per-core CPU utilization (`cpu.PercentWithContext`, one call
seeded at startup so the first real tick is not a zero reading), memory/swap
used+total, **available memory** (`mem_available_bytes`, gopsutil's `Available`:
`MemAvailable` on Linux — not total minus used, because reclaimable page cache counts as
available), 1/5/15 load averages (0 on platforms without load-average support), and
one aggregated network-interface counter. Every sub-metric degrades independently to
its zero value on error — a missing subsystem never fails the whole `Collect`, and for
`mem_available_bytes` that `0` means *not measured*, never "no RAM free".
`mem_available_bytes` is consumed by the **agent itself**, not the gateway: each cycle
the collect loop pushes it, with the GPUs' total memory, to the runtime manager, which
builds the host-RAM admission pool from it and derives the default VRAM budgets from
the totals ([Agent-Managed Model Runtime
§5.1](agent-runtime-manager.md#51-the-per-gpu-data-model), [§5.2](agent-runtime-manager.md#52-the-three-gates)).
The gateway's ingest does not read the key and the routing summary's `ram_*` columns
are unchanged.

### 8.2.2 GPU metrics

`DetectGPUCollectors` (`collector.go`) probes, in order, `NewNvidia`, `NewAMD`,
`NewApple` and keeps every one whose `Available()` is true. A host can have more
than one GPU vendor active (a mixed NVIDIA + AMD host, [ADR-122](../09-architecture-decisions.md#adr-122--mixed-vendor-gpu-hosts-vendor-index-identity-drm-fdinfo-measurement-per-spec-visibility-vulkan-ordinal-mapping-same-host-rpc-members)),
so every GPU carries **`vendor`** (`nvidia`, `amd`, `apple`; the collector that
found it) beside its vendor-local `index`: the two together are the GPU's
identity, because both vendors number their cards from 0. `vendor` is
`omitempty` and absent from an older agent's sample, whose GPUs are the
server's legacy vendor's ([Agent-Managed Model Runtime §3.10](agent-runtime-manager.md#310-mixed-vendor-gpu-hosts)).
The gateway sanitizes it on ingest (lower-cased, anything but the three values
dropped to empty) and stores it, with **`pci_bus_id`**, in the sample's
`gpus_json`; the portal's performance series shows the vendor, and the runtime
status rows' `gpus[]` carry it too:

| Vendor | File | Tool | Notes |
|---|---|---|---|
| NVIDIA | `nvidia.go` | `nvidia-smi --query-gpu=... --format=csv,noheader,nounits` | Index, name, UUID, util%, mem used/total (MiB→bytes), temp, power draw, fan%, driver version, PCI bus id; `[N/A]`-style sentinels map to 0 |
| AMD | `amd.go` | `rocm-smi --json` (`--showid --showproductname --showuse --showmeminfo vram --showtemp --showpower --showdriverversion --showbus --showuniqueid`) | Parses the `cardN`-keyed JSON object, in both the pre-4.0 (3.x) key spelling and rocm-smi 4.x's. Name: `Device Name`, else `Card Series`/`Card series`, else `Card Model`/`Card model`. `Unique ID` is the UUID and `PCI Bus` the `pci_bus_id`; VRAM total/used come from `--showmeminfo vram`. `N/A`-style sentinels mean "not reported". A `"system"` entry supplies the driver version for every card. The `index` is the **KFD topology GPU rank** (the ROCr ordinal `ROCR_VISIBLE_DEVICES` addresses), joined to each rocm-smi card **by PCI address** (a KFD node's `domain` and `location_id` = bus<<8 \| device<<3 \| function): the rocm-smi `cardN` key is no longer assumed to equal that rank. The join is all-or-nothing; only when the topology is unreadable or a card does not join do the cards keep their `cardN` key as the index and the join is not published, so the AMD VRAM measurers measure nothing ([Agent-Managed Model Runtime §5.3](agent-runtime-manager.md#53-unknown-vram-resolves-itself-by-measurement)) |
| Apple | `apple.go` | `ioreg -r -c IOAccelerator -d 1` | Regex-scrapes the integrated-GPU text dump; always exactly one GPU (`Index 0`); memory is in-use/allocated **system** memory (Apple unified memory has no separate VRAM total) |

The per-GPU `MemTotalBytes` these collectors report is also what the runtime manager's
**default VRAM budgets** are derived from, so it is now an admission input and not only a
display ([ADR-083](../09-architecture-decisions.md#adr-083--resource-accounting-is-on-by-default-vram-budgets-auto-detect-from-device-totals-and-an-operator-budget-overrides)):
the agent keeps the last good total per GPU (a failed `nvidia-smi` cycle does not erase
it), and **skips Apple**, whose "total" is allocated memory rather than a ceiling.

### 8.2.3 Power draw (watts)

`DetectPowerCollector(cfg PowerConfig)` (and `DetectPowerAndTempCollectors(cfg PowerConfig)`,
which shares the same power composition) composes the OS-native collector, on Linux the privileged
helper and hwmon sources, the optional hostpower HTTP collector and an optional LHM source, first
non-nil reading per metric wins (native RAPL/virtiofs, then helper, then hwmon, then hostpower, then
LHM). The helper source is composed only on Linux, when the agent does not run as euid 0 and
`helper_socket` is set (its Linux default), so a root agent's result is unchanged
([ADR-117](../09-architecture-decisions.md#adr-117--a-root-only-agent-helper-serves-rapl-counters-and-dimms-over-a-peer-checked-unix-socket-so-the-linux-agent-runs-unprivileged)):

| Source | File | Platform | Mechanism |
|---|---|---|---|
| RAPL | `rapl.go` | Linux, and Windows when `powercap_root` is set | Reads `<powercap root>/intel-rapl:*/energy_uj` (Windows: `intel-rapl_*`, only under a configured root such as a virtiofs drive; root defaults to `/sys/class/powercap`, configurable via `powercap_root`; in a Proxmox guest it is the virtiofs-mounted synthetic tree published by `server-agent hostpower`) and derives watts from the energy delta between consecutive ticks (wraparound-corrected via `max_energy_range_uj`); sums `package*` domains for CPU watts and uses a `psys` domain for system watts. `energy_uj` is root-only since CVE-2020-8694, so a non-root agent gets nil here (best-effort, never an error) and the helper source below fills in |
| helper | `helper_power.go` | Linux, agent not euid 0, `helper_socket` set | GETs `/v1/rapl` from the root `server-agent helper` over its Unix socket (`helper_client.go`: always dials the helper's socket, fixed URL `http://op-agent-helper`, no proxy, no redirects, body capped at 4 KiB) and applies the RAPL rules to the served top-level zones (keyed by `zone`): `package*` summed for CPU, `psys` for system, per-zone delta with wraparound correction, nil on the first sample and after any failure (which drops every baseline). The helper serves a reading cached for 250 ms; Δt is the difference of the responses' `read_ns`, so a cached reading (unchanged `read_ns`) yields nil and keeps the baselines instead of 0 W, and the next fresh one spans the whole interval (at the 250 ms interval floor about every other helper sample carries no value and the metric falls through to the next source or stays empty; at the 1 s default every sample is fresh). A response without `read_ns` (an older helper) falls back to the agent clock. First success logged at Info, failures at Debug |
| hwmon | `hwmon_power.go` | Linux | System watts only, from the first readable `/sys/class/hwmon/*/power*_input` (microwatts, instantaneous, world-readable); fills system watts when neither RAPL nor the helper had a `psys` domain |
| hostpower | `hostpower_http.go` | any OS (when `hostpower_url` is set) | GETs `<hostpower_url>/v1/energy` from the Proxmox host service (1 s timeout, body capped at 4 KiB, own transport with no proxy, no redirects, `Authorization: Bearer` when `hostpower_token` is set; with `hostpower_tls_fingerprint` and an `https://` URL TLS 1.3 accepting only the pinned server certificate, a mismatch failing the handshake before the request is sent and logged at Warn once per mismatch episode, while a pin with `http://` or an invalid pin fails every request without a connection, [ADR-118](../09-architecture-decisions.md#adr-118--hostpower-http-over-tls-13-with-a-self-signed-server-certificate-the-guest-pins-by-sha-256)) and derives watts from the `energy_uj` delta like RAPL (`max_energy_range_uj` 0: a decrease is 0 J); any error, non-200, a body without `vmid` or a changed `vmid` yields nil and re-baselines |
| powermetrics | `power_darwin.go` | macOS | Runs `powermetrics --samplers cpu_power -n 1` (needs root); CPU package watts only — total system watts is not obtainable CGO-free (SMC PSTR) and stays nil |
| LHM | `lhm_power.go` | Windows (after RAPL over a virtiofs `powercap_root` and hostpower) + Linux fallback | GETs a LibreHardwareMonitor Remote Web Server `/data.json` tree and matches a `"Power"` sensor named `"CPU Package"` (Intel) or bare `"Package"` under a CPU `SensorId` (AMD `/amdcpu/…`), excluding the Intel "System Agent" sub-rail from the system-rail match |

### 8.2.4 CPU temperature

`DetectTempCollector(lhmURL)` mirrors the power composition:

| Source | File | Platform | Mechanism |
|---|---|---|---|
| gopsutil/hwmon | `temp_linux.go` + `temp_pick.go` | Linux | `sensors.TemperaturesWithContext` (no root — hwmon `temp*_input` is world-readable), then `pickCPUTemp` picks a coretemp `package`, else k10temp `tctl`/`tdie`, else a generic `cpu`+`thermal`/`package` sensor |
| LHM | `lhm_temp.go` | Windows (only CPU-temp path) + Linux fallback | Matches a `"Temperature"` sensor named `"CPU Package"`, or `"package"`/`"tctl"`/`"tdie"`/`"die"` under a CPU `SensorId`; explicitly excludes Intel's "Distance to TjMax" countdown sensor |
| — | `temp_other.go` | macOS | No native source; nil unless LHM-equivalent is wired |

### 8.2.5 Static hardware inventory

`CollectHardware` (`hwinfo.go`) builds a one-shot `sample.SystemReport`: CPU
model/vendor/physical-cores/logical-threads and total RAM from gopsutil, OS/kernel
from `host.InfoWithContext`, and per-OS mainboard/BIOS/DIMM detail via
`platformHardware`:

- **Linux** (`hwinfo_linux.go`): mainboard/BIOS from `/sys/class/dmi/id` (`dmi.go`,
  all `0444` world-readable files); per-DIMM detail from the raw SMBIOS table
  `/sys/firmware/dmi/tables/DMI` (root-only), decoded in-process by
  `ParseSMBIOSMemory` (`smbios.go`: type 17 only — size, locator, memory type,
  rated else configured speed; never serial, asset tag, part number or UUID). An
  agent running as root reads the table itself; otherwise it asks the privileged
  helper's `GET /v1/memory-modules` (same parser, body capped at 64 KiB) within the
  2 s source budget, and when that yields nothing the agent retries just this
  fetch every 30 s until the first successful reply; a reply with modules updates
  the report and re-sends it, an empty one just ends the retry
  ([ADR-117](../09-architecture-decisions.md#adr-117--a-root-only-agent-helper-serves-rapl-counters-and-dimms-over-a-peer-checked-unix-socket-so-the-linux-agent-runs-unprivileged)).
  Without either, RAM total only. `dmidecode` is not used.
- **Windows** (`hwinfo_windows.go`): WMI queries (`Win32_BaseBoard`, `Win32_BIOS`,
  `Win32_PhysicalMemory`) needing no admin rights; no serial/UUID column is ever
  selected.
- **macOS** (`system_profiler.go`): `system_profiler` output for mainboard/BIOS
  identity.

The GPUs come from the same per-vendor collectors telemetry uses (§8.2.2), each
bounded by the 2 s source budget. A collector that errors drops its cards from
the report and is logged at Warn (`hardware inventory: gpu collect failed`, with
the collector's name); one that answers with no cards is logged at Debug.
**`Run` collects the inventory once at start and otherwise only re-sends the
cached copy**, so a GPU whose driver is not ready at that moment would be missing
from the report until the agent restarts, while telemetry reports it a second
later. On a ROCm host this is a boot race, not a hypothetical: the agent unit
starts after `network-online.target`, a few seconds before amdgpu has finished
initializing every card. The agent therefore compares each telemetry tick's GPUs
(`vendor`, `index`) with the cached inventory, and when telemetry sees one the
inventory lacks it re-collects the whole inventory and, if the fresh collect
improves on the cache (it misses fewer of telemetry's cards and none the cache
had: a collector can time out on the retry too), replaces the cache (keeping memory modules the helper
retry filled in when the fresh collect has none), hands the runtime the new
Vulkan mapping, logs it at Info and re-sends the report. Re-collects run on
`Run`'s goroutine, at most one per 10 s and at most six over the agent's
lifetime, after which one Warn names the GPUs still missing; an inventory that
covers what telemetry sees costs nothing beyond the comparison.

Per GPU the report carries `index`, `name`, `uuid`, `driver_version`,
`memory_total_bytes` and `pci_bus_id` — the last three `omitempty`, so a
consumer can tell "not reported" from "reported blank" — and, from an agent
that declares `gpu_vendor_identity` (#434), three more, each `omitempty`:

- **`vendor`** (`nvidia`, `amd`, `apple`), as on the telemetry GPU (§8.2.2).
- **`vram_measurable`**: the backends whose per-process VRAM the agent can
  measure on this card, an array of `cuda`, `rocm`, `vulkan`. NVIDIA's
  compute-apps (and Windows PDH) measurer sees CUDA and Vulkan processes, so
  `["cuda","vulkan"]`; AMD with the DRM fdinfo measurer `["rocm","vulkan"]`, AMD
  on the KFD fallback `["rocm"]`; absent when nothing measures the card (Apple,
  an AMD card whose PCI join failed). It is evaluated on every report, after the
  collectors ran, because the AMD part depends on the collector's PCI join.
  The portal decides its RPC-member estimate and `--tensor-split` exemptions
  from it when present ([Agent-Managed Model Runtime §5.3](agent-runtime-manager.md#53-unknown-vram-resolves-itself-by-measurement)).
- **`vulkan_ordinal`**: the card's position in the Vulkan loader's device
  enumeration (the index `GGML_VK_VISIBLE_DEVICES` addresses), absent when
  unknown. The agent runs `vulkaninfo` (5 s timeout) with each hardware report
  on a host with GPUs and maps each Vulkan device's PCI address to its
  ordinal; a card listed twice (two Vulkan drivers for one card) gets none.

The report itself gains **`vulkan_device_count`**: how many Vulkan devices the
probe saw, CPU devices such as llvmpipe included (they occupy ordinals); `0`
or absent when unknown or not probed. It also gains **`gpu_legacy_vendor`**:
the vendor (`nvidia`, `amd`, `apple`) the agent's runtime gives a GPU without
one, taken from the agent's startup detection rather than from `gpus`, which
misses a vendor whose collector timed out; absent on a host without a GPU tool.
The gateway backfills and stores exactly this value ([Agent-Managed Model Runtime §3.10](agent-runtime-manager.md#310-mixed-vendor-gpu-hosts)).
The gateway sanitizes all five on ingest
(unknown `vram_measurable` entries dropped, the list de-duplicated and sorted,
a negative ordinal or count dropped, an unknown legacy vendor dropped) and stores them in `report_json`; the
portal's hardware table shows the vendor, the Vulkan ordinal and the
measurable backends.

**`pci_bus_id` is the cross-API anchor, but not itself the identity.** It
comes from `nvidia-smi --query-gpu=pci.bus_id` on NVIDIA and from rocm-smi's
`PCI Bus` on AMD. `ioreg` reports nothing of this form, so Apple leaves it empty
rather than inventing an equivalent, as does an AMD host whose rocm-smi omits it
(pre-4.0); every consumer must render without it. The GPU's identity is
(`vendor`, `index`) ([ADR-122](../09-architecture-decisions.md#adr-122--mixed-vendor-gpu-hosts-vendor-index-identity-drm-fdinfo-measurement-per-spec-visibility-vulkan-ordinal-mapping-same-host-rpc-members));
the bus address is what the other APIs speak, so the agent resolves through it:
the AMD collector joins rocm-smi's cards to the KFD ranks on it, the DRM fdinfo
measurer maps a client's `drm-pdev` to the AMD index through that join, and the
Vulkan mapping ties a Vulkan ordinal to a card by it. It is also the one handle
that maps to a physical slot and survives renumbering on the 4×/8×
identical-card hosts that are the normal AI-server build (an `index` can
renumber across reboots, which is what the GPU-budget rows'
`expected_uuid`/`expected_name` drift detection exists to catch). Spec GPU rows,
budgets and the admission arithmetic key on (`vendor`, `index`), never on the
bus id. In the gateway its one logical reader is the portal's vendor guess for a
report **without** `vendor` (an older agent's) in the NVIDIA-only RPC-member
exemptions (`gpuLooksNVIDIA`): a name marking the card as AMD (`amd`, `radeon`,
`instinct`) means not NVIDIA first, and only then does a non-empty bus id count
as NVIDIA, as a fallback for NVIDIA names without a vendor keyword. A report with
`vendor` is read by its vendor.

Privacy is a schema-level guarantee, documented on `sample.SystemReport`
(`server-agent/internal/sample/system_report.go`): the struct has **no** serial,
board/chassis UUID, or MAC-address field at all — there is nothing to strip. GPU
`UUID` and `pci_bus_id` are the identifier-like exceptions (device and slot
addresses, not personal or host identity).
The one place a hardware address is used at all is the LAN interface list on the
telemetry sample (§8.2.8), and there only as a keyed hash: the raw MAC never
leaves the host, and `SystemReport` still carries none
([ADR-119](../09-architecture-decisions.md#adr-119--a-host-local-agent-key-keyed-interface-ids-and-a-sealed-token-cache-a-lan-servers-address-follows-its-reported-interfaces)).

### 8.2.6 Optional inference-server scraping

Two more collectors run only when configured: `NewScraper` (`scrape.go`) GETs a
Prometheus `/metrics` endpoint and sums the running/waiting request counters into
the sample's `ActiveRequests`/`QueueDepth`, auto-detecting the server family per
counter — vLLM (`vllm:num_requests_running`/`vllm:num_requests_waiting`),
llama.cpp (`llamacpp:requests_processing`/`llamacpp:requests_deferred`), or TGI
(`tgi_batch_current_size`/`tgi_queue_size`; added alongside the per-child probe
below, since TGI has no `_running`/`_waiting`-shaped names of its own); a
model-status collector (`loaded.go`) polls an OpenAI/llama-swap/llama.cpp/LiteLLM
-shaped endpoint to learn which models are currently loaded, feeding
`LoadedModels`.

**This scraper targets one external endpoint, agent-wide** — the
`OP_AGENT_METRICS_URL`-configured case for a *classic*, non-managed
application. A `server_agent` mapping's own per-child metrics use the
**same** `NewScraper` type, but pointed at each managed child's own loopback
port and its own resolved `MetricsPath`, and land on the corresponding
`runtimes[]` entry rather than the sample's top-level fields — a
structurally separate, multi-model path that coexists with this one on the
same agent process without conflict. See [Agent-Managed Model
Runtime §3.4](agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation)
and [§10](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time).

### 8.2.7 Unprivileged ICMP ping

`internal/ping` (gateway-side, `gateway/backend/internal/ping/ping.go`) implements a
raw-socket-free ICMP echo over a UDP-datagram ICMP socket
(`golang.org/x/net/icmp`), gated by the kernel's `net.ipv4`/`net.ipv6`
`ping_group_range` including the process GID (`ErrICMPUnavailable` otherwise). On
Linux, an unprivileged `SOCK_DGRAM` ICMP socket rewrites the Echo ID to the socket's
source port for demultiplexing, so a reply's ID never matches what was sent; `PingHost`
therefore matches replies by **Echo `Seq` + the echoed payload bytes**
(`pingPayload = "op-gw-ping"`) instead, which round-trip unchanged on every
platform. This is used for on-demand reachability probes (e.g. NetBird peer checks),
independent of the ServerAgent telemetry stream.

### 8.2.8 LAN interface candidates

`collector.InterfaceCollector` (`server-agent/internal/collector/netif.go`)
lists the host's **LAN address candidates** for a `lan` RPC cluster
([Networking & Mesh §12](networking-mesh.md#12-rpc-cluster-policies-op-gw-rpc)):
every interface that is up, not loopback and not a NetBird `wt<n>` interface,
with its IPv4 addresses minus `100.64.0.0/10`, link-local and loopback; an
interface left without an address is not listed. Each entry carries `id`,
`id_kind`, `name`, `ipv4` (the source address of the default IPv4 route
first, then the RFC 1918 addresses in ascending order, then the rest in
ascending order), `virtual` (a name prefix such as `docker`, `br-`, `bridge`,
`veth`, `vEthernet`, `podman`, `cilium`, `tun`, `utun` or `wg`) and `preferred`,
set on exactly one entry of a non-empty list: the interface that carries the
source address of the default IPv4 route first, then an RFC 1918 address, then a
physical interface, then the name. The `id` is what a stored choice matches:
with an `agent_key` configured (`id_kind: keyed`) the first 16 bytes, as hex, of
HMAC-SHA256 over the hardware address under the interface-id subkey (the name
alone for an interface without one, the address plus the name when several
candidates share one, as VLAN sub-interfaces do), so it survives a rename and
cannot be reversed without the key; without a key (`id_kind: name`) the name.

The list is live state, not inventory, so it rides on the periodic **telemetry
sample** (`interfaces`, a pointer: `[]` is a reported empty list, an absent
field means unchanged). The agent enumerates every 5 s and sends a list only
when it differs from the last delivered one and has stayed unchanged for 10 s,
so a flapping link or a starting container does not churn the gateway; a
reconnect and the system-report cadence send the current list again, since a
delivery only means the transport accepted the sample. The gateway keeps at most 32 interfaces
of 8 addresses each, drops every address in `100.64.0.0/10` or equal to the
server's `netbird_ip`, and writes the result through the targeted writer
`UpdateServerLANInterfaces` (`ai_servers.lan_interfaces`, migration 116) only
when it changed. It re-derives the server's `lan` clusters only when the
effective LAN address, the head identity addresses or the fallback state
changed; an old agent sends no field and the row stays "never reported" ([ADR-119](../09-architecture-decisions.md#adr-119--a-host-local-agent-key-keyed-interface-ids-and-a-sealed-token-cache-a-lan-servers-address-follows-its-reported-interfaces)).

### 8.2.9 Disk telemetry

With `storage_*_dir` or `install_*_dir` configured, the sample carries `disks[]`,
one entry per volume: `volume` (mount point or drive), `dirs` (the kinds that live
there, never the paths), `total_bytes`, `free_bytes` and optional `read_bytes` /
`write_bytes` counters. Directories on one volume merge; a directory whose volume
cannot be resolved is one entry `unresolved:<kind>` without I/O counters (read/write); a failing or
hung directory is skipped because every call is bounded by the collect timeout.
The gateway drops entries with `free > total`, `total == 0`, an empty volume or no
known kind, strips unknown kinds, keeps the first entry of a duplicate volume and at
most 16 entries, and stores the result in `server_telemetry_samples.disks_json`
(migration 127). The performance history and the live view carry it as `disks`, and
the portal shows it in the "Speicher" panel ([Storage Servers §5](storage-servers.md#5-disk-telemetry)).

## 8.3 Telemetry ingest: agent → gateway

### 8.3.1 Transports

The agent's main loop (`server-agent/internal/agent/agent.go`) runs a
`select` over independent tickers, each defaulted and clamped in
`server-agent/internal/config/config.go`:

| Env var | Default | Floor | Purpose |
|---|---|---|---|
| `OP_AGENT_INTERVAL` | 1s | 250ms | Telemetry collect+send cadence |
| `OP_AGENT_SYSTEM_REPORT_INTERVAL` | 30m | 1m | Hardware-inventory re-send cadence (POST self-heal; WS re-sends on every reconnect, so this is only a backstop there) |
| `OP_AGENT_TRANSPORT` | `websocket` | — | `post` (one HTTP POST per sample) or `websocket` (one persistent connection) |

On startup the agent collects the hardware inventory once (`collectHardware`),
sends it, then ticks: each cycle runs the composed host/power/temp/GPU collectors
and the optional scraper/model-status poller (each independently best-effort —
one failing source never drops the rest of the sample), builds a `sample.Sample`,
and calls `poster.Post`. The transport is an interface satisfied by either:

- **POST** (`client.Client`): `Authorization: Bearer <OP_AGENT_TOKEN>` on every
  request; up to 3 attempts with exponential backoff, retrying only transport
  errors and 5xx (a 4xx returns immediately).
- **WebSocket** (`client.WSSender`): one persistent connection to
  `/api/agent/v1/stream`, bearer token passed via the dial's HTTP headers; an
  active `pingLoop` (30s interval, 10s timeout) detects a dead connection, and a
  reconnect uses jittered backoff (capped at 30s) or a short jittered delay after a
  clean close/stable session. Both `telemetry` and `system_report` are sent as typed
  JSON frames (`{"type": "...", "data": ...}`) over the same connection.

### 8.3.2 Shared ingest core

Both transports funnel into the **same** transport-agnostic functions on the
gateway side (`gateway/backend/internal/gateway/agent_ingest.go`), so behavior never
diverges between POST and WS:

- `ingestTelemetrySample(ctx, serverID, req, raw)` — per-tick telemetry.
- `ingestSystemReport(ctx, serverID, raw)` — hardware inventory.

Authentication is identical for every agent route
(`gateway/backend/internal/gateway/agent_auth.go`, `authenticateAgent`): extract the
bearer secret, hash it, and resolve it to a `server_id` via
`Routes.LookupAgentToken` — there is no separate "agent identity" field in the
payload; the **token is the server's identity**. A request on the mesh
(NetBird) listener additionally feeds `AgentTransport.Report(serverID, r.TLS !=
nil)` so the mesh-vs-public transport gate never arms on a proxied observation (see
[Security, Auth & RBAC](security-auth-rbac.md) for token issuance and scoping).

```mermaid
sequenceDiagram
    participant A as ServerAgent
    participant GW as Gateway (agent_auth + ingest*)
    participant St as routing.Store
    participant Idle as idleTracker
    participant Perf as ServerPerf (SSE fan-out)
    participant Pres as AgentPresenceRegistry

    Note over A: every OP_AGENT_INTERVAL (default 1s)
    A->>GW: POST /api/agent/v1/telemetry (Bearer token)<br/>or WS frame {type:"telemetry"} on /api/agent/v1/stream
    GW->>GW: authenticateAgent → serverID (from token)
    GW->>GW: telemetryFromRequest (routing summary)<br/>+ telemetrySampleFromRequest (rich sample, bounds-checked)
    GW->>St: AIServerByID(serverID)
    St-->>GW: server (404 → agent.unknown_server)
    GW->>St: UpsertTelemetry (routing summary: cpu_load, ram_*, vram_*, gpu_count)
    GW->>St: UpdateServerLastSeen (last_seen_at, updated_at only)
    GW->>St: InsertTelemetrySample (per-GPU/host history row)
    GW->>Idle: Observe(serverID, watts)
    GW->>Perf: publish(sample)
    Perf-->>GW: SSE to Server Detail live charts
    GW->>GW: LoadedModels.SetAgentReport / AgentCertReports.Report / AgentProxyStatus.Report
    GW->>GW: AgentFeatures.Set → RuntimeStatus.SetAppliedConfigETag → RuntimeStatus.publish (in that order)
    GW->>Pres: ReportReactivated(serverID, window)
    Pres-->>GW: inactive→active edge? → maybeFireReactivation (out-of-band health probe)

    Note over A: every OP_AGENT_SYSTEM_REPORT_INTERVAL (default 30m, or on WS reconnect)
    A->>GW: POST /api/agent/v1/system-report (or WS {type:"system_report"})
    GW->>GW: authenticateAgent → serverID
    GW->>GW: sanitizeSystemReport (clamp strings/slices, drop nothing-to-drop: no serial/UUID/MAC fields exist)
    GW->>St: UpsertServerHardware(serverID, canonical JSON)
```

A telemetry frame produces **two** persisted representations from one payload: a
compact routing summary (`server_telemetry`, columns `cpu_load`/`ram_*`/`vram_*`/
`gpu_count` — derived from the wire's `host`+`gpus`, per
`server-agent/internal/sample/sample.go`'s wire-contract comment) used by the
scorer, and a rich per-GPU/host history row (`server_telemetry_samples`,
migrations 3/4/28/30) used by the Server Detail charts and the energy engine.
Every numeric field is bounds-checked (`telemetrySampleFromRequest`): non-finite or
negative values are rejected outright for required scalars, and silently coerced to
`nil`/clamped for optional nullable metrics (`CPUPowerW`, `SystemPowerW`,
`CPUTempC`) — a single bad sensor reading degrades gracefully rather than
poisoning the persisted series.

The sample also carries three **additive** keys for the
[agent-managed model runtime](agent-runtime-manager.md), recorded only
*after* every store write in the ingest has succeeded — a report is evidence, and
evidence is not stamped on a failed write:

- **`capabilities`** — parsed tolerantly as `{"features":[…]}`. Anything
  malformed, wrongly shaped or absent yields an empty feature set and never
  rejects the sample; every other key is ignored, so a new capability key is a
  backward-compatible addition. `AgentFeatures.Set` is a **full-snapshot
  replace**, never a merge. Do not add a version here: the agent version rides on
  the sample's top-level `agent_version`, which is what is persisted and
  rendered. One name the gateway gates real behaviour on is **`multipart_proxy`**
  (declared by the agent from 0.9.0, on the agent's list only): the agent's
  runtime router finds the child to start from the `model` **part** of a
  `multipart/form-data` body, which an image edit
  ([API Compatibility & Inference
  §3.5](compatibility-and-inference.md#35-openai-images-edits)) is. Before relaying
  an edit to an agent-launched model the gateway asks
  `AgentFeatures.Has(serverID, "multipart_proxy")` and, when it is false, answers
  404 `images.edit_unavailable` and relays nothing — trying the route could not
  tell an agent without multipart support from an unmanaged model, both answering
  `404 runtime.model_not_managed`. The registry is in memory, so the check is
  **fail-closed**: it is false for a server that has never reported, which is
  *every* server after a gateway restart until its next sample, and the
  full-snapshot replace takes the grant away again from an agent that reconnects
  as a build without the name
  ([Agent-Managed Model Runtime
  §7](agent-runtime-manager.md#7-feature-negotiation)).
- **`runtimes`** — one entry per managed spec: `spec_id`, `model`, `state`,
  `since`, `pid`/`port` (omitted when there is no live process), `in_flight`,
  `restarts`, `context_size`/`active_requests`/`queue_depth` (the per-child
  probe result — not `omitempty`, so an agent that never probes a given field
  reports it as an explicit `0` rather than omitting the key; see
  [Agent-Managed Model Runtime
  §10](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time)
  for when each is filled), `metrics_probe`/`context_probe` (each a `string`,
  one of `ok`/`unreachable`/`na` (`context_probe` additionally `router` for a
  llama.cpp multi-model router server, issue #55), or `""` when not reported — the
  reachability of the endpoint each numeric field above came from, so a
  forgotten `--metrics` flag or a genuinely unsupported endpoint is no longer
  indistinguishable from a real, measured `0`; see [Agent-Managed Model
  Runtime §10](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time)
  for the exact rules), `gpus[]` of `{index, vram_measured_mb}` (omitted when
  nothing was measured this cycle, and explicitly sorted by index because it is
  built from a Go map), `ram_measured_mb` (the spec's managed child's resident host
  RAM in MB, **one spec-level scalar beside `gpus[]` and never inside it** — RAM has
  no GPU axis; RSS off Windows, the private working set on it; `omitempty`, so an
  unmeasured spec, a host with no RAM measurer, an exited process and every agent that
  predates the field send no key, and `0` means *unknown*, never "needs no RAM";
  declared by the agent feature `runtime_ram_measurement`, 0.14.0), `image_options` of `{samplers, schedulers,
  output_formats, limits, defaults}` (a `stable_diffusion_cpp` child's own
  image options, read from the same `/sdcpp/v1/capabilities` document as its
  `image` verdict and riding the same `capability_source_sdcpp` gate; a nil
  pointer, so the key is omitted, for every other runtime and for a document
  not yet read, while a non-nil value with zero fields means the document was
  read and states no options; `limits` and `defaults` are always present when
  it is, a numeric zero or `""` meaning *unknown*; the gateway keeps it only
  in the volatile runtime-status registry — see [API Compatibility &
  Inference §3.4](compatibility-and-inference.md#34-openai-images-generations)),
  and `last_error` of `{message, at, exit_code, failures,
  stderr_tail, code, log_file_tails}` (`log_file_tails`: the end of each declared
  log file of the failed generation, agent 0.26.0,
  [Agent-Managed Model Runtime §14.9](agent-runtime-manager.md#149-log-files)). When a runtime driver is active it **also overrides
  `loaded_models`** to
  contain only specs in state `running` — `starting` deliberately does not count,
  because prefer-loaded routing must never send traffic to a model that cannot
  answer yet.
- **`runtime_config_applied_etag`** — the ETag of the runtime-config document the agent
  has **applied**: the acknowledgement that turns "the gateway pushed an
  override" into "the override is in force". Top-level, beside `agent_version`,
  because it is a property of the one document and not of any spec — and because
  `runtimes` is omitted entirely for a document with no specs, which is a
  legitimate desired state whose application a caller may well be waiting to
  hear about. Omitted when there is nothing to acknowledge, and the absence is
  the contract a consumer's fallback keys on: an older agent, a `file`-mode
  agent (which discards the gateway's document, so it has none of the gateway's
  to acknowledge), or one whose `runtime_manager` negotiation is not currently
  active. Declared as the agent feature `runtime_config_ack`, because a caller
  cannot otherwise tell "still working on it" from "will never answer".
  What it means precisely, and the boundary that makes it safe to trust, is
  [agent-runtime-manager §7.2](agent-runtime-manager.md#72-the-applied-document-acknowledgement).

**Two ingest-side ordering rules on those registry updates are contracts, not
tidiness.** All of them run **after every store write succeeded** — a report is
evidence about what the agent is doing *right now*, and stamping it while the
sample itself failed to persist would claim a freshness the gateway does not
have. And within them, `runtime_config_applied_etag` is recorded **before** the
runtime-status snapshot is published, because the two are read together by one
consumer: the VRAM benchmark's isolation wait is *woken* by a published frame and
then reads the acknowledgement registry
([agent-runtime-manager §11.6](agent-runtime-manager.md#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs)).
Recording first is what makes "the acknowledgement I can read is at least as
fresh as the frame that woke me" true; reversed, a frame reaches the subscriber
which then reads the *previous* acknowledgement, discards the frame as
inadmissible and waits for the next sample — a telemetry interval each time, and
on a run whose only remaining frame was that one, the whole bound. Both
statements are non-blocking and adjacent, so no deterministic runtime
observation can separate the two orders; the rule is pinned by a source-order
assertion instead (`TestIngestRecordsTheAcknowledgementBeforePublishingTheFrame`,
the technique `cmd/gateway`'s wiring tests already use), with the observable
half — that both facts reach the wait over the wire at all — driven end to end
through this very core.

Two absent-vs-empty rules on `runtimes` are contracts, not incidental:

1. With **no** runtime driver the sample is byte-identical to the pre-feature
   shape — the key is absent entirely, not `null` and not `[]`. That is the
   compatibility guarantee for every agent that never negotiates the feature, and
   it is pinned by a test asserting the marshalled JSON never contains the
   substring `"runtimes"`.
2. For an agent that *does* support the feature, **every sample must carry the
   full current snapshot.** Omitting the key is additive at the schema level but
   *replaces* the gateway's per-server status snapshot with empty at the
   behaviour level — there is no "leave it as it was" option, which is why the SSE
   `snapshot` and `update` frames carry the identical shape. A bandwidth
   optimisation that sends `runtimes` "only when changed" makes the portal's live
   runtime table visibly flicker empty between ~1 s samples, and looks like a
   portal bug.

The gateway-side runtime status this feeds is held in a **volatile in-RAM
registry and never persisted** (a stderr tail can carry prompt fragments, which
the payload-capture policy forbids at rest, and so can a log file's tail);
`last_error.stderr_tail` and `last_error.log_file_tails` are clamped on ingest
(`clampRuntimeLogFileTails`: at most four entries, each kept to its last 2048 bytes).

**`gpus[]` has two independent consumers, and they answer different
questions.** The write-back below persists it onto the spec's GPU row — the
durable value admission reads — while the status stream republishes it with
`measured_at`, the **gateway's** arrival time for the frame that carried it
(never the sample's own `reported_at`, which is a claim rather than an
observation). Only the stream can answer "how old is this number?": the stored
row carries no timestamp and the write-back skips an unchanged value, so a
store poll reads an arbitrarily old measurement as a fresh one. A measured `0`
reaches neither consumer — it means *unknown* — and a frame that measured
nothing carries neither `gpus[]` nor `measured_at`, so no timestamp is ever
published with nothing to be fresh about. See [Agent-Managed Model
Runtime](agent-runtime-manager.md) §10.

**`ram_measured_mb` is persisted like `gpus[]` and published like it, without the watermark.** The
write-back (`writeBackRuntimeRAM`, run beside `writeBackRuntimeVRAM` after every store
write in the ingest has succeeded) writes a strictly positive value onto
`agent_runtime_specs.ram_measured_mb` for a spec the reporting server **owns** (the
same `RuntimeSpecByID` → `MappingByID` → `ApplicationByID` chain, with the cross-server
`Warn`), memoised per distinct `spec_id`, bounded by the same runtimes cap, and an
unchanged value is **not rewritten** (the stored value is read once with the ownership
check and compared). There is no per-axis lock on it or on the VRAM write-back any
more ([ADR-084](../09-architecture-decisions.md#adr-084--the-effective-resource-value-is-maxmeasured-manual-the-manual-figure-is-a-floor-and-the-per-spec-vram-lock-is-retired)):
ownership is the only gate. **The live status stream republishes it** as
`RuntimeStatusDTO.ram_measured_mb` (`omitempty`), on the same strictly-positive rule,
so a spec's live figure reaches the portal on the next frame and a frame that
measured nothing clears it; it does **not** stamp `measured_at`, which stays the
per-GPU watermark, so there is no RAM counterpart of it. The portal's RAM column takes
`max(live, durable, estimate)` and falls back to the durable spec value when there is no
live figure; the per-GPU and VRAM-total cells apply the same rule per card to the
frame's `gpus[]`
([Agent-Managed Model Runtime
§10](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time)).
A measured `0` or an absent key is dropped from both homes and never zeroes a stored
value.

**`context_size`/`active_requests`/`queue_depth` split the same way `gpus[]`
does, but each field picks only one of the two homes — never both.**

- **`context_size` is durable, `gpus[]`-style.** `writeBackRuntimeContext`
  (`agent_ingest.go`, run right alongside `writeBackRuntimeVRAM` after every
  store write in the ingest has succeeded) resolves each reported spec id's
  owning mapping — through the **same** server-ownership chain
  (`RuntimeSpecByID` → `MappingByID` → `ApplicationByID` → `application.ServerID`)
  the VRAM write-back uses, so an agent authenticated for one server can never
  overwrite a mapping belonging to another — and, for a value that actually
  changed, calls the **pre-existing** `UpdateMappingContextProbe`: it sets
  `model_mappings.context_size`, `metrics_source = "probe"` (the existing
  provenance value an automated probe writes, alongside `"benchmark"` and
  `"opportunistic"` — see [Routing & Model Selection
  §7](routing-and-model-selection.md#7-model-selection-metrics) — there is no
  separate `"agent"` value), and `metrics_updated_at`. A `metrics_locked`
  mapping is left untouched (the VRAM and RAM write-backs have no such lock: they
  are gated on ownership alone, [ADR-084](../09-architecture-decisions.md#adr-084--the-effective-resource-value-is-maxmeasured-manual-the-manual-figure-is-a-floor-and-the-per-spec-vram-lock-is-retired)).
  Comparing against the mapping's **currently stored**
  `context_size` — not against what this spec id reported last sample — is
  what keeps a stable context window from costing one write per second per
  mapping forever, the identical write-amplification argument
  `writeBackRuntimeVRAM` makes above.
- **Live `active_requests`/`queue_depth` are volatile, `measured_at`-style —
  and go one step further: they are never persisted onto a mapping at all.**
  There is no per-mapping active/queue column, and none was added for this
  feature: a number that changes every telemetry cycle is not a fact worth a
  row history, it is the *current* value, and it already has a channel built
  for exactly that — the same volatile in-RAM `RuntimeStatus` registry
  `gpus[]` publishes through, keyed the same way (`spec_id`). What **is**
  durable, and only when the reporting agent declares the `runtime_model_probe`
  capability, is the **per-server** telemetry aggregate:
  `ServerTelemetry.ActiveRequests`/`QueueDepth` are set to the **sum**, each
  runtime clamped to `>= 0` before summing, across every entry in that
  sample's `runtimes[]` —
  **replacing**, never adding to, whatever the legacy top-level scrape (§8.2.6)
  produced, since adding would double-count an agent that still runs both.
  This is what keeps a multi-model `server_agent`'s per-server load figure
  (the one the routing scorer's base telemetry read has always used)
  populated even though no single external `/metrics` target exists for a
  server running several independent children. Live per-model routing and the
  Models catalog read the volatile registry directly rather than the
  per-server aggregate — see [Agent-Managed Model Runtime
  §11.7](agent-runtime-manager.md#117-live-runtime-state-on-the-models-catalog)
  and [Routing & Model Selection
  §3](routing-and-model-selection.md#3-candidate-scoring).

**The reader that needed the watermark, and the discipline it added.** The
**VRAM benchmark**
([agent-runtime-manager §11.6](agent-runtime-manager.md#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs))
is the first consumer that must attribute an observation to something it just
did, and it reads **both** live streams for it: the per-server per-GPU sample
ring (`serverPerfRegistry`) for its before/after totals, and the runtime-status
stream for the drain confirmation *and* the agent's own per-process
measurement. Neither of the two facts it needs can be answered from the store —
a `stopped` row has no timestamp and neither does a measured VRAM value — so
the rule it follows is worth stating for any future reader of these streams:

> **Subscribe first, then act, and count only what the channel delivers.**
> `subscribe` registers its channel under the registry's own lock before it
> returns, and `publish` collects its targets under that same lock, so a frame
> delivered to a subscription was published *after* the registration completed.
> A run that subscribes after its own write therefore knows every frame it
> receives is newer than that write, with no comparison between the gateway's
> clock and the agent's — and it **discards the subscription's snapshot**, which
> is the one thing that may predate it.

That is why the benchmark never polls either registry's stored snapshot for
freshness, and why a pre-existing `stopped` state cannot be mistaken for the
effect of a write the run just made.

**The write-back skips an unchanged value, and the skip lives on the gateway,
not on the agent.** Rule 2 above forbids the obvious agent-side saving — a spec
whose measurement has not moved must still be *reported*, or the portal's live
table flickers — but nothing obliges the gateway to *rewrite* what it already
holds. It used to: the `UPDATE` was unconditional and every sample is a full
snapshot, so a spec whose measurement was merely stable cost one write per
second per `(spec, gpu)` indefinitely, which on an idle overnight server with a
handful of measured specs is of the order of a million identical `UPDATE`s a day
against a table with a dozen rows. `writeBackRuntimeVRAM` now reads the stored
rows once per distinct owned `spec_id` and writes only what differs.
Comparing against the **store** rather than against what the agent last sent is
what makes it converge: the stored value can change out from under a
long-running agent (deleting and re-adding a GPU row resets it to `0`), and an
agent that had suppressed its own unchanged report would never resend. A failed
read degrades to writing unconditionally — a missed comparison costs one
redundant write, a wrong one would silently drop a real measurement.

> **A recurring wire-shape trap, worth stating once.** A nil Go collection and
> a nil `json.RawMessage` marshal as `null`, not `{}`/`[]`, and the TypeScript
> portal treats `null` as a crash-class value. The countermeasures are
> structural and must be preserved: one canonical `sample.EmptyCapabilities()`
> shared by both `Sample.Normalize()` and the agent's `capabilitiesJSON()` so
> both producers emit identical bytes; the same normaliser forcing a non-nil
> `Verdicts` slice inside a per-runtime `Capabilities` wrapper that is itself
> present (a nil WRAPPER is a distinct, meaningful state — see §8.4.3); the
> runtime config parser normalising every collection; the report builder
> re-applying that normalisation so a zero-value config (the parse-error case)
> still marshals `[]`/`{}`; and a custom marshaller mapping a nil
> measured-VRAM map to `{}`. Anything handing out a `json.RawMessage` must
> return a **fresh copy per call** — it is a `[]byte`, so a package-level
> literal shared by reference lets any future write through one sample's field
> corrupt the value for every other sample. Any path that builds a wire struct
> without going through the normaliser can reintroduce `null`.

### 8.3.3 Hardware inventory sanitization

`sanitizeSystemReport` (`agent_ingest.go`) enforces `maxHardwareGPUs=64`,
`maxHardwareModules=128`, `maxHardwareStringLen=256`: every free-text field is
truncated via `clampHardwareString`, every numeric field clamped non-negative, and
both slices capped and forced non-nil. The report is then **re-marshaled to a
canonical JSON blob** — since `agentSystemReport` is a fixed Go struct with no
serial/UUID/MAC field, decoding into it and re-encoding intrinsically drops any
extra field a hostile or buggy agent might send; there is no separate deny-list to
maintain. The result is stored verbatim as `routing.ServerHardware.ReportJSON`
(`server_hardware` table, migration 29).

### 8.3.4 Agent presence and reactivation

`AgentPresenceRegistry` (`agent_presence.go`) is an in-memory `map[serverID]lastSeen`
stamped by every successful `ingestTelemetrySample`. `Reporting`/`ReportingWithin`
answer "did this server report within its freshness window", where the *effective*
window is per-server-override-else-system-default
(`routing.EffectiveAgentPresenceTimeoutSeconds`; system default
`OP_AI_GATEWAY_AGENT_PRESENCE_TIMEOUT_SECONDS`, config default **15s**, overridable
live via System Settings). This backs the portal's "Agent" status column
(unconfigured / inactive / active). `ReportReactivated` atomically stamps *and*
reports an inactive→active edge; `maybeFireReactivation` uses that edge to trigger
an immediate out-of-band health/availability probe for just that server instead of
waiting for the fleet-wide health ticker.

### 8.3.5 Server availability history

Availability is sampled by a periodic health loop (`gateway/backend/cmd/gateway`),
independent of the telemetry tick: it derives a server's health from its
reachable/active application counts, and writes one
`routing.ServerAvailabilitySample` (`server_availability_samples`, migrations 23/24/
25/27) whenever `(health, agent_reporting, netbird_connected)` **changes**, or every
5 minutes regardless (a heartbeat anchor so a long unchanged run is still visible).

Because the writer only inserts on change-or-heartbeat, a period where the gateway
itself was not running (or not sampling) leaves a real gap in the raw series that
looks structurally identical to "nothing changed." The read-side reducer
(`routing.ReduceAvailabilitySamples`, `internal/routing/sample_reduce.go`,
called from both the SQLite and in-memory stores) makes this gap explicit rather than letting the
frontend re-infer it: a pre-pass flags `GapBefore = true` on any sample whose raw
predecessor is more than a 10-minute floor away, and the collapsing pass that folds
contiguous same-state runs always preserves state transitions and gap boundaries.
`GET /api/portal/servers/{id}/availability` surfaces this as `gap_before` in
`availabilityPointDTO`; the frontend paints the interval leading into a
`gap_before=true` point as *unknown* rather than incorrectly holding the prior
state forward.

> **`reachable` alone cannot distinguish "confirmed up" from "never checked".**
> The portal's application DTO defaults to `reachable: true` with
> `last_checked_at: null` for a never-probed application — and whenever the
> health-registry reader is nil — because the cold-start default is deliberately
> lenient; only a real probe stamps the timestamp (`enrichReachability`). So any
> alert, UI signal or test assertion that means "a probe has confirmed this" must
> require a **non-null `last_checked_at`**. Without that check, an assertion on
> `reachable: true` cannot fail.

## 8.4 Usage & activity analytics

### 8.4.1 The usage event

Every served request (success or failure) produces exactly one `usage.Event`
(`gateway/backend/internal/usage/recorder.go`), recorded once at the single accounting
choke point, `Server.recordUsage` (`inference_complete.go`). Its fields cover full attribution:
user/token/service/project id+name, session id/source/agent id, the vendor
account id that served it (`account_id`, `''` off the vendor path; the account's
display name is a separate, read-time-only `account_name` on the list DTO, see
"Vendor-account rows" below), API flavor, model
(requested + effective provider model), route/provider/host, token counts, latency,
HTTP status/error code, content type, the decision-emulation mark (`decision_emulated`, below), the
vendor **window reading** (below), and (additively) energy/cost.

**The window reading** (migration 122) is four columns on a vendor-account row:
`vendor_window_pct` (the vendor's long usage window, used percent `0..100`, `-1` = unknown),
`vendor_window_reset_at` (the window's reset, whole seconds UTC, `NULL` = unknown),
`vendor_window_minutes` (its length, `0` = unknown) and `vendor_window_family_other` (the
response also carried another Codex model family's window). `recordUsage` parses them from
the upstream response headers of a vendor-account request (`parseVendorWindowReading`:
Anthropic's `7d` utilization and reset, Codex's `secondary` percent, reset and minutes); every
other row, and every row recorded before the migration, stores the unknown sentinels, because a
zero-value `Event` would otherwise store 0 %. They are evidence only: the subscription share of
a request is derived from them at read time and never stored
([External Vendor Accounts §5.6](external-vendor-accounts.md#56-cost-price-table-and-api-equivalent)).
The per-account reads index `usage_events(account_id, created_at)`.

The model name is carried through three stages, each its own column: `requested_model`
(the client's original name, before any per-token resolution) → `model` (the
effective gateway model, after the token's override rules, catch-all, and
unknown-model redirect — see
[Routing & Model Selection §2.1](routing-and-model-selection.md)) →
`provider_model` (the upstream application's own model name, after
model-mapping). Keeping the first column is what makes a redirected request
traceable: the pair says both what the client asked for and what it actually
got.

**Token accounting split**: `resp.Usage.InputTokens` is the OpenAI-canonical figure
(includes both cache subsets), kept that way so client-facing responses stay
wire-correct per protocol. `recordUsage` splits it into three **disjoint** stored
buckets so they map cleanly onto Anthropic-style read/write pricing:

```
input_tokens (fresh)  = InputTokens − CachedTokens − CacheWriteTokens   (floored at 0)
cached_tokens          = cache READ tokens
cache_write_tokens     = cache WRITE/creation tokens (0 for OpenAI/Responses)
input + cached + write + output == total_tokens
```

For an Anthropic translate call these two buckets are non-zero only when the request
carried a prompt-cache breakpoint, which the gateway places only behind the
`anthropic_prompt_caching_enabled` system setting
([External Vendor Accounts, Translate prompt caching](external-vendor-accounts.md#translate-prompt-caching));
a native passthrough reports whatever the client's own `cache_control` produced.
The Activity cache-read tile is visible by default and the cache-write tile is not.

**Cross-protocol session-id signals** (`session_extract.go`): the gateway derives a
per-request `SessionID`/`SessionSource`/`AgentID` from the endpoint-appropriate
natural signal, in priority order — an explicit `X-OP-AI-Gateway-Session-ID`
override header (used by the portal's own chat loopback, source `"chat"`) beats a
per-endpoint header, which beats a per-endpoint request-body field:

| Endpoint | Header signal | Body fallback | Source label |
|---|---|---|---|
| `/v1/responses` (Codex) | `session_id` | `prompt_cache_key` | `codex` |
| `/v1/chat/completions` (generic OpenAI) | — | `prompt_cache_key`, else `user` | `openai` |
| `/v1/messages` (Claude Code / Anthropic) | `x-claude-code-session-id` (+ `x-claude-code-agent-id` for subagents) | `metadata.user_id` | `claude-code` / `anthropic` |

Because Codex and generic OpenAI traffic share `api_flavor="openai"`, the
discriminator is the **endpoint**, not the flavor — `sessionEndpoint` distinguishes
them explicitly.

**Vendor-account rows: an attributed Server cell and a gateway-derived
tokens/s** (#182). A request served by an external vendor account
([External Vendor Accounts](external-vendor-accounts.md)) has no AI server, so
its `host` and `server_name` are empty, and what identifies it is `provider`
(`vendor_openai`, `vendor_openai_subscription`, `vendor_anthropic`, `vendor_gemini`) plus
`account_id`; an OpenAI-compatible account (x.ai, OpenRouter, Kilo, Gemini through its shim, Custom)
appears as provider `vendor_openai` with its `account_id`, since it is served by the
same client, whereas a native Gemini (`google_native`) account appears as
`vendor_gemini`. No vendor reports a generation rate (no `timings` object of any
kind), so without help such a row also stores `tokens_per_second = 0` and
Activity renders it as never measured. Two things make it readable:

- **`account_name`: a transient, read-time attribute of the list DTO.** `usage.Row`
  (which embeds `usage.Event`) carries `account_name` (`json:"account_name,omitempty"`)
  next to the event's persisted `account_id`. It is not a column and no store
  selects it: `Portal.Service.Usage` fills it after the page is read
  (`attachUsageAccountNames`), resolving once per **distinct** account id, and
  only for a viewer who may **read** the account: its **owner**, a co-manager of it
  while it is shared or full, a member that can route to it through a resource group, or
  an elevated **system admin** — the same read rule as the account itself
  (`visibleVendorAccountName`, [External Vendor Accounts
  §8](external-vendor-accounts.md#8-authorization-by-share-level)), because an account is
  a credential rather than shared infrastructure. For every other viewer
  (a plain admin or a project member looking at someone else's row) the name is
  withheld and the row still carries `account_id`. It is fail-soft by
  construction — a nil routing store, a hard-deleted account (`usage_events.account_id`
  has no foreign key, so ids dangle on purpose) or any lookup error leaves the name
  empty rather than failing the list — and it is deliberately **not** gated on the
  `vendor_accounts_enabled` flag, so history keeps its names after an operator
  switches the feature off. The portal's Server cell (`vendorServerLabel.ts`,
  `ServerLabelText`) renders a vendor row as `<vendor label> · <account_name>`, or,
  when no name was resolved for this viewer, `<vendor label> · <short account_id>`
  with the full id in a tooltip; a self-hosted row is unchanged (`server_name`,
  else `host`).
- **A derived rate over the generation window.** The stored row's
  `tokens_per_second` is the exact output-token count over the **generation
  window** — first token of any kind (reasoning included) to the end of the stream —
  through the same `minGatewayRateWindow` (50 ms) floor every other gateway
  derivation uses (`flooredRate`). It is **streaming only** and it is derived
  **only when the provider reported no rate of its own**: a reported rate is a
  measurement and is never replaced by an estimate. Three paths do it:

  | Path | Window opens at | Window ends at | Derived by |
  |---|---|---|---|
  | **Translate stream** (all three client flavors served by a vendor target through `CompleteStream`) | the first Text **or** Reasoning delta (the `requestProgress` first-token stamp; `streamSession.finish` hands it to `recordUsage` as `usageMeta.GenStart`) | the moment `recordUsage` runs | `recordUsage`, on the **stored event only** |
  | **OpenAI Responses passthrough** (every target since #426; vendor targets only before) | the first of the four Responses content frames: `response.output_text.delta`, `response.reasoning_text.delta`, `response.reasoning_summary_text.delta`, `response.function_call_arguments.delta` | the last observed byte of the stream | `usageScanner.usage()`, which also requires the authoritative `response.completed` frame |
  | **Anthropic Messages passthrough** | the first `content_block_delta` | the last observed byte | `usageScanner.usage()`, requiring the authoritative `message_delta`; unchanged by #182 and #426, and **not** vendor-gated |

  The translate derivation has four guards, each load-bearing: the provider rate
  must be `0`; the target must be a **vendor** target (`VendorAccountID != ""`);
  the row must be **token-metered** (`billing_unit == ''`, since the XOR above
  demands zero in every token column and both rates of a non-token row); and
  `OutputTokens > 0` with a stamped `GenStart` (a tool-only translate stream, whose
  argument fragments surface only once it ends, stamps none, and neither does any
  non-stream call site). The Responses passthrough derivation is no longer
  vendor-gated (#426): it runs for a **self-hosted** upstream too, as the
  Anthropic one always did, so a Codex request to an upstream that sends no
  `timings` (Strata's `strata serve`) is rated; an upstream that does report
  `predicted_per_second` still wins (see §8.4.3). Reasoning is counted on both paths
  on purpose: a reasoning model's `output_tokens` **includes** its reasoning
  tokens, so a window that opened at the first answer text would leave the
  reasoning phase out of the denominator and inflate the rate. What stays `0`: a
  non-streaming (buffered) response, a passthrough stream cut off before its
  terminal frame, a translate stream that never produced a countable delta, a
  window under the 50 ms floor, and a self-hosted target on the translate path.
- **Where the derived figure goes — and where it does not.** The derived rate
  **does** enter the Stats tokens/s histograms (§8.4.2) and the Activity
  tokens/s sort and range filter, because both read the stored event rows. That is
  accepted and consistent: it is the same quantity the portal chat run shows for
  the same request, and the Anthropic passthrough already stores a gateway-derived
  rate on its rows in exactly the same way (the benchmark runner derives its own
  figure with the same arithmetic). It does **not** feed
  the routing throughput EWMA. The translate path writes the figure to the stored
  event only and never to `resp.Usage`, which is what the EWMA feed reads; the
  Responses passthrough figure does arrive in the returned usage, but the EWMA
  feed requires the serving application's opportunistic-metrics opt-in
  (`Target.OpportunisticMetrics`), which no vendor target carries. So a gateway
  estimate on a vendor row can never become a routing input (see "a recorded rate
  is a routing input" in §8.4.3). A **self-hosted** passthrough row is different
  since #426: its derived generation rate feeds the EWMA of an opted-in
  application exactly as the derived Anthropic generation rate always has; the
  gateway-measured prompt rate is recorded on the row but never feeds the EWMA
  (§8.4.3).
- **Verify-live caveat: Responses clients that do not ask for a reasoning
  summary.** The OpenAI platform and the Codex backend stream a reasoning model's
  reasoning only as `response.reasoning_summary_text.delta`, and only when the
  client's request asked for it (`reasoning.summary`). A Responses client that does
  **not** request a summary emits no reasoning deltas at all, so the window opens
  at the first text delta, the reasoning phase falls out of the denominator, and
  the derived rate is **overstated for that client**. Codex and any
  summary-requesting client are unaffected. This is read off the wire contract
  and **not yet measured against a live OpenAI endpoint**; treat the figure for a
  non-summary client as an upper bound until it is.
- **The Server and tokens/s columns ship hidden.** In the Activity table
  `server_name` (the Server column) and `tokens_per_second` are both
  `defaultVisible: false` (`activityColumns.ts`), so the attributed Server cell and
  the derived rate appear only once a user enables those columns from the column
  menu. This is a note on the current default, not a requirement.
- **Known gaps, recorded as follow-ups rather than implied away.** (1) The live
  **ActiveRequestsPanel** row of an in-flight vendor request is **not**
  attributed: the live DTO (§8.4.3) carries no provider or account fields, so
  showing `<vendor> · <account>` there needs a backend DTO change. (2) The
  Activity **`server` text filter and the `server` group-by match `server_name`
  server-side** (the filter also `host`, both empty on a vendor row), so a vendor
  row cannot be found, or grouped, by vendor or account name; closing that needs a
  SQL join against the account table in the store. Until then vendor rows fold
  into the empty-server bucket, and the expanded member rows show the attributed
  label.

**Emulated decision rows: the `decision_emulated` mark** (migration 120, #380, [ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380)). A decision
request (`/v1/decisions`, `/v1/systemone`) answered by emulation on an OpenAI subscription account's chat model
([Compatibility & Inference §3.10](compatibility-and-inference.md#310-openai-decisions) item 13) or on a self-hosted chat model whose
stored decision mode is `emulate` (item 14) records
`usage.Event.DecisionEmulated` (`json:"decision_emulated"`, always emitted, the `usage_events.decision_emulated`
column). `recordUsage` reads it off the target (`Target.DecisionEmulated`), which the resolver sets on an emulating vendor
target and the gateway on its copy of a self-hosted target whose route settled to `emulate` (`settleSelfHostedEmulation`), only for
such a request, so **every** row of an emulated request carries it (a success, an upstream or
provider failure, an unreadable answer, a translator or emulator refusal after the resolve) and no other row
does. A subscription row is otherwise a vendor row: token-metered from the Responses usage (cached tokens split off as
above), `account_id` the serving account, `provider_path` `/responses`, cost 0. A self-hosted row is otherwise that target's row:
token-metered from the chat usage, on the serving server and route, `provider_path` the chat path the client posted to
(`/v1/chat/completions`, Ollama's `/api/chat`). `usage.Row` embeds the event, so
the flag reaches the Activity list API with no DTO change; the Activity table shows an outlined **Emulated** chip
beside the model in the Model column (`ActivityTable.tsx`, i18n `usageDecisionEmulated`), so the mark is only
visible while that column is shown (it is by default). The time-series projection does not read it.

**The billable measure is a `(billing_unit, billing_quantity)` pair** (migration
v81), not a scalar, and it is an **XOR** with the token columns.
`billing_unit == ''` means the row is **token-metered**: the five token counts
are its measure, and `billing_quantity` must be `0` (the XOR is enforced from
both sides, so "meaningless" is not the same as "ignored"). Any other value —
`image`, `audio_second`, `audio_bytes` (`internal/usage/billing.go`) — means
`billing_quantity` is the measure and every token-denominated column is `0`.
The full decision, including why a scalar `units` column would have been wrong
in three separate ways, is
[ADR-041](../09-architecture-decisions.md#adr-041--a-billable-measure-is-a-unit-quantity-pair-never-a-scalar).
Four properties of the contract are load-bearing and easy to undo by accident:

- **The XOR covers SEVEN columns, not five.** `ValidateBillingXOR` requires a
  non-token row to carry `0` in `input_tokens`, `output_tokens`,
  `total_tokens`, `cached_tokens` and `cache_write_tokens` **and in
  `prompt_per_second` and `tokens_per_second`**. The two rates are in the
  invariant deliberately: they are not token counts, but `ComputeHistogram`
  (§8.4.2) bins over **non-zero** values only, so a stray rate on a non-token
  row would enter the speed histograms with nothing there that could fail it.
  `recordUsage` validates, logs a violation at `Error`, and records the row
  **unmodified** — repairing it silently would destroy the evidence that a
  producer is wrong, and dropping it would lose a request from billing.
- **`''` is a POSITIVE assertion that the row is token-metered, and a one-way
  one.** That is what makes v81's defaults (`text not null default ''`,
  `double precision not null default 0`) backfill all recorded history
  *truthfully* rather than merely conveniently, and why no LLM path changed.
  It is the opposite of `energy_source`'s `''` (§8.4.4), which means *not yet
  processed*, is the reconciler's work queue, and is therefore expected to be
  written over. Nothing may ever **default to** `billing_unit == ''`: reading
  it as "unknown" turns the column back into the lie the pair replaced.
- **A unit may only come from ENDPOINT IDENTITY, never from the provider
  response.** Nine of the twelve `recordUsage` call sites pass a zero
  `provider.Response` — every error, timeout, client-disconnect and
  capacity-queue-rejection path (the CP4 queue inside `Resolve`, *not* the
  principal limiter, which never reaches `recordUsage` at all; see
  [Compatibility & Inference
  §13](compatibility-and-inference.md#13-errors)) — so a response-derived unit
  would record a **failed** image request as token-metered with a zero
  measure. The unit
  travels on `usageMeta` instead, filled by the call site from the endpoint it
  is serving, and left at its zero value by every token-metered call site.
- **There is deliberately no normalizer.** An unknown unit is
  `ErrBillingUnitUnknown`, an error — never a clamp to `''`. Clamping is the
  ordinary-looking move (`NormalizeSort` in the same package does exactly that,
  harmlessly), but here it would assert token-metering about a request that is
  not token-metered. Do not add one.

`usage.Row` embeds `usage.Event`, so the pair reaches the Activity list API
with no DTO in between; there is no separate mapping step to keep in sync.

**`image` is the first unit to arrive on those rails, and it changes none of
them.** `/v1/images/generations` ([Compatibility & Inference
§3.4](compatibility-and-inference.md#34-openai-images-generations)) records
`billing_unit: "image"` on **every** one of the five `recordUsage` call sites
it can reach — its own two, plus the three in `proxyNative` it shares with the
other native-passthrough flavors — success and failure alike, because the unit
is endpoint identity and the bullet above admits no exception for an error
path. On the three shared sites the unit is derived from the caller's own
`APIFlavor` rather than defaulted, which is what keeps a chat passthrough
answering `''` there.
The XOR then keeps the five token counts and the two rates at zero for those
rows, which is exactly what it was built to do; no migration, no new column and
no LLM path changed.

**`/v1/images/edits` records on the same rails, with two differences worth
stating.** The unit is the same (`image`), the quantity is the same
response-sourced count of produced `b64_json` entries, and a failure leaves it
`0`. What it counts is **output** images only: the source image(s) and the mask an
edit carries are **unmetered**, so a two-input edit bills like a zero-input
generation. And the row's `provider_path` is `/v1/images/edits`, not the
generations path: `recordUsage` recomputes it from the flavor, so the endpoint is
threaded through the per-call metadata (`usageMeta.Endpoint`) rather than read
back off the relay. An edit refused before anything was relayed —
`images.edit_unavailable`, or a prepared body too large for the agent
(`413 request.body_too_large`) — is one error row billed as `image` with no host,
route or provider path, because no upstream was called.

**`/v1/audio/speech` is the second producer: `audio_second`, with a duration read off a
response header.** The unit is endpoint identity again, so every speech
`recordUsage` site carries `billing_unit: "audio_second"`, success and failure alike
(a routing refusal, a failed or timed-out relay and an upstream-error relay record
it with quantity `0`), derived from the caller's own `APIFlavor` on the shared
`proxyNative` sites and set outright on the speech-only ones. The row's token counts
and both rates stay zero (`ValidateBillingXOR`), because the usage scanner is nil
for speech and so no count or rate can reach the row, and its `provider_path` is
`/v1/audio/speech`. What differs from images is **where the quantity is read**: not
from a counter over the body (a binary WAV has nothing to count), but from the
upstream's own `X-AudioCPP-Audio-Duration-Ms` response header, divided by 1000
(`setSpeechBillingQuantity`, `internal/gateway/speech_handler.go`; the header is the
upstream's, passed in beside the exchange because the exchange is built before any
response exists). **Where that header is absent or empty** (a target that is not audio.cpp, such as sglang-omni,
[ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)) the quantity is instead the audio data bytes the relay actually forwarded divided by the byte rate of the
returned WAV's `fmt ` chunk (a header size field is not trusted; a `pcm` answer is tallied the same way); a present
but unusable header is not a fallback case and stays the Error log and `0`. It is the same kind of value as the image count, a **measurement**
taken from the response, and it follows the same rule: set only when the full body
reached the client (`status == "success"`), `0` on every other outcome. A duration
is *usable* when it parses as a finite number greater than zero; an absent, empty,
non-numeric (`"1500ms"`), zero, negative or `NaN`/`Inf` value is not (`ParseFloat`
accepts the last two, and either would poison every sum the usage views take). **A
2xx speech response with no usable duration is logged at `Error`** with the request
id, the model, the server and the raw header value, and the row records `0`, for the
reason the images count does: `(audio_second, 0)` on a successful relay is
indistinguishable from a genuinely empty clip, so the gap is made loud instead of
repaired. This is also why `response_format` is restricted to `wav` (and `pcm`, which is stripped from
that same WAV, [ADR-069](../09-architecture-decisions.md#adr-069--non-stream-speech-pcm-is-a-wav-header-strip-not-a-transcode-the-gateway-relays-the-data-chunk-of-a-16-bit-mono-wav-as-headerless-pcm-refuses-any-other-clip-after-synthesis-and-leaves-mp3opusflacaac-to-264); [API
Compatibility & Inference §3.6](compatibility-and-inference.md#36-openai-audio-speech)):
the header is present only on audio.cpp's `audio/wav` answer, and `json` and
`b64_json` carry none, so a relayed one would trip this log on every success. The
other metering headers (`X-AudioCPP-Wall-Ms`, `X-AudioCPP-RTF`) are not billed and
are not forwarded to the client; they reach only the payload capture's summary
([Security §14](security-auth-rbac.md#14-capture-redaction-of-sensitive-headers),
[ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)).

**`/v1/audio/transcriptions` is the third producer: `audio_second` again, with the
duration read off the response BODY.** It shares speech's `openai_audio` flavor, so the
flavor cannot tell the two apart and the quantity's source is keyed on the endpoint
(`isTranscriptionEndpoint(ex.endpoint)`: the plain route and the one-shot diarizing route `/v1/audio/transcriptions/details`,
[ADR-082](../09-architecture-decisions.md#adr-082--diarized-transcription-a-one-shot-v1audiotranscriptionsdetails-relay-a-result-driven-speaker-view-with-no-capability-verdict-and-a-speaker_transcript-content-part),
whose document carries the same `timing` block and so bills the same way): `setSpeechBillingQuantity` skips a
transcription, which sends no `X-AudioCPP-Audio-Duration-Ms` header and would otherwise
log an Error on every success while leaving its quantity at 0, and
`setTranscriptionBillingQuantity` (`internal/gateway/transcription_handler.go`) is the
transcription's setter. The unit is endpoint identity, as for speech, so **every**
transcription `recordUsage` site, a refused or failed request included, carries
`billing_unit: "audio_second"`, with token counts and both rates at zero (`ValidateBillingXOR`,
since the usage scanner is nil for the flavor), and its `provider_path` is
`/v1/audio/transcriptions` (`/v1/audio/transcriptions/details` for the diarizing route; the endpoint is threaded through `usageMeta.Endpoint`, as for
an image edit, because `recordUsage` recomputes the path from the flavor and the flavor
would say speech). The quantity is audio.cpp's own measurement of the **input** audio,
`timing.audio_duration_ms` of the JSON response divided by 1000; when the body has no `timing.audio_duration_ms` key at
all (a target that is not audio.cpp, [ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)) it is the duration of the uploaded WAV part instead,
and when that measures nothing (a non-WAV upload, a WAV whose header cannot be believed) the seconds sglang-omni states,
`usage` `{"type":"duration","seconds":N}` with `N` a positive finite number. A present but unusable value, or neither a
measurable WAV nor such a statement, stays the logged `0`. The `timing` block is
the **trailing** field of `{"text": ..., "timing": {...}}`, so the relay buffers the
whole body, up to the transcription body cap, before it writes (a response over the cap or
one that breaks off is a 502 `transcription.upstream_error` with quantity `0`; [API
Compatibility & Inference §3.7](compatibility-and-inference.md#37-openai-audio-transcriptions)),
and the quantity is decoded from the very bytes that went to the client. It follows
speech's rule: set only when the full body reached the client (`status == "success"`),
`0` on every other outcome, a client that disconnects mid-write included. A duration is
*usable* when `timing.audio_duration_ms` is a JSON **number** that is finite and greater
than zero; an absent `timing` or field, a `null`, a numeric **string** (`"2000"`, a shape
the upstream does not produce, so billing on it would be a guess), zero, a negative, a
value past float range, or a body that is no JSON object is not. **A 2xx transcription
with no usable duration is logged once at `Error`** with the request id, path, model,
server, the field name and the **size** of the body, and the row records `0`, for
speech's reason (`(audio_second, 0)` on a successful relay is indistinguishable from a
genuinely empty recording). The body's **content is deliberately not logged**: it is the
transcript, which is the user's spoken content. Only the one numeric field is decoded; the
text is skipped, not copied ([ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)).

**A STREAMED transcription bills `audio_second` from the UPLOADED WAV header instead, on a
clean completion only.** When the gateway relays audio.cpp's SSE (a `mode=streaming` model,
[ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript),
issue #262) there is no response `timing.audio_duration_ms` to read — the streamed
`transcript.text.done` of audio.cpp carries only `ttft_ms` — so the quantity comes from the **uploaded
WAV header**: the `data` chunk's byte count over the format's byte-rate gives the duration,
and `audio_second = duration / 1000`. Where the upload measures nothing (no WAV, or a WAV whose
header cannot be believed) the quantity is the `usage` `{"type":"duration","seconds":N}` the
**last** `transcript.text.done` states, sglang-omni's, held to the one-shot rule above (`type`
exactly `duration`, `N` positive finite; a done event after `[DONE]` is not read), [ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni).
That fallback is keyed on the stream, not the target type; audio.cpp's done event states no usage. The unit is unchanged (endpoint identity, token
counts and both rates zero), and the rule is the same **loud-zero** rule, tightened to a
clean completion: the quantity is set **only** when the stream ended with both the terminal
`transcript.text.done` **and** `[DONE]` seen, and a stream that ends without both while the
relay otherwise ended `success` (an error-status cut is already an error row) — or an upload
that is not a parseable PCM WAV beside a done event whose usage is absent or unusable (the log's
`usage` field says which) — records `0` and is logged once at `Error`. A
**forged-header guard** bounds under-billing from both directions: the uploaded bytes may not
exceed the header's declared `data` size by more than about 16 KiB — audio **hidden behind a
small or zero `data` chunk**, which would under-report the duration, is a loud zero — and the
`fmt` chunk must be self-consistent (`byteRate == sampleRate * blockAlign`, `blockAlign ==
channels * ceil(bits/8)`), so an **inflated byte-rate** cannot shrink the computed duration.
A `data` size that declares **more** than the upload holds (a truncated file, or an
oversized declaration) is no measurement either: it returns `(0, false)` and is a loud zero,
not a normal bill of the declared duration. That zero is no under-bill, because audio.cpp
refuses such an upload: probed live against audio.cpp v0.9.1, a truncated file, a `data`
size declared 1 MiB too large and `0xFFFFFFFF` all fail with HTTP 500 `failed to read WAV
data chunk`, in a buffered request and in a `stream=true` request to a `mode=streaming`
model alike, so the call never completes and no clip is transcribed for the zero (a future audio.cpp that decodes a short `data`
chunk would make it one, and is answered by billing from the bytes the upload holds).
The residual a real WAV can hide is that trailing slack (about 16 KiB, ≈ 0.5 s at 16 kHz
mono 16-bit, longer at a lower byte rate), and a consistently forged header is self-defeating
because audio.cpp would then mis-transcribe the clip the header describes. The WAV-header
math is exact for a PCM WAV, and the upload is one because audio.cpp refuses a non-WAV one,
which then never completes; the **non-streaming path is unchanged**, still billing from the
response body above.

**A STREAMED speech call has no duration to read, so the relay COUNTS what it relays, and its
unit is `audio_second` or `audio_bytes` by mapping state** ([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives), issues #253
and #263, which amends ADR-041 (c) on the success path only). When the gateway relays audio.cpp's
stream (a `mode=streaming` model asked with `stream: true`) the response carries no
`X-AudioCPP-Audio-Duration-Ms` header and no sample rate: the SSE `speech.audio.done` states only
`timing.ttft_ms`, and raw PCM states nothing. `speechStreamScan` (`internal/gateway/speech_stream.go`)
is fed each chunk **after** it was written and flushed to the client, so it never delays a byte,
and counts the PCM: the sum of the decoded base64 `speech.audio.delta` payloads, or the bytes of a
raw `application/octet-stream` body. `setStreamedSpeechBillingQuantity` then decides the measure,
and only on a **clean completion** (`speech.audio.done` then `[DONE]`; for raw PCM, which has no
terminal frame, a body the upstream closed at a clean EOF, never a read error) with nothing lost
(an unreadable frame, a delta that is not base64 or a line past the 16 MiB bound each mark the
scan lost, because billing a short count would be a silent under-bill):

| Outcome | `billing_unit` | `billing_quantity` |
|---|---|---|
| Clean completion, the mapping's output byte rate cached (`model_mapping_cache`, `output_byte_rate`, learned by the speech benchmark, which names one cached preset voice for a configured clone model, [ADR-076](../09-architecture-decisions.md#adr-076--a-configured-preset-clone-streams-in-the-portal-the-speech-benchmark-names-a-cached-preset-voice-both-exclusion-layers-relax-for-a-clone-model-with-presets-only-and-the-output-byte-rate-is-assumed-voice-independent)) | `audio_second` | PCM bytes ÷ byte rate — exactly what the one-shot header would have stated |
| Clean completion, no rate cached, an `sglang_omni` target whose `X-Sample-Rate`, `X-Channels` and `X-Bit-Depth` give a usable rate | `audio_second` | PCM bytes ÷ (sample rate × channels × bit depth / 8) |
| Clean completion, no rate cached (not benchmarked yet, not mono 16-bit PCM, or a reference-only clone model, which is never benchmarked) and no header rate | `audio_bytes` | the PCM byte count |
| Any other outcome (error status, copy error, idle timeout, client gone, no terminal events, a lost count, no audio) | `audio_second` | `0` |

The rule of the unit above is **preserved in the form that protects it**: every failure,
refusal and aborted-stream row keeps the endpoint-identity unit `audio_second`, so a failed
request is never mislabelled, and only the success path chooses between the two audio units, from
**mapping state** (is the rate cached?) and, for an `sglang_omni` target only, the format the
response headers state. Those headers count only when each is stated exactly once as a plain
decimal positive integer, the bit depth is a whole number of bytes and the product is a usable
rate by the cached rate's own rule (`routing.ParseOutputByteRate`); a present but unusable or
repeated one, or one missing beside the other two, gives no rate, never a guessed one, and is
logged at `Warn`, naming the header, when the header rate would have been used, and three usable
headers whose product is no usable rate are logged the same way, naming all three. The capture
keeps the three among the speech metering headers, so a bill over the header rate can be audited
([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)).
sglang-omni's event stream ends after `speech.audio.done` with no `[DONE]`; the relay writes
that sentinel itself on a clean close after the done event with no error frame (an `error`
event, or the agent router's untyped `{"error":{...}}` frame, by the audio benchmark's rule) and
nothing lost, so the completion rule above holds for it unchanged, and a failed write of it is an
error row that bills zero. The quantity is never a
partial count: a stream cut short delivered some audio and bills none, and the two shapes that
would read as a success that billed nothing (a stream that ended without a completion the gateway
can count, and one that completed with no audio) are logged once at `Error`, the loud-zero rule
of this section. A client that disconnects **at or before the stream's termination**, including
right after the final frame, is a `provider.client_disconnected` error row of `(audio_second, 0)`:
the relay decides the status as soon as the copy returns, and a non-`success` row never reads the
rate or bills a quantity (a billed success after a disconnect effectively cannot occur). The rate
read of a `success` row uses a context stripped of cancellation purely defensively, to cover the
window after that status decision. `audio_bytes` is **unpriceable in Tier 3**: the modeled tier's guard returns
the terminal `unpriceable` provenance for any non-token unit (§8.4.4), and a coefficient applies
only on an exact unit match, so no modeled watt-hour figure exists until one declares
`audio_bytes` (the token-blind measured and estimated tiers still apply on a host that has power
telemetry); the non-token disclosure counts (`NonTokenRequests`) work unchanged, and the
portal's unit chip shows the raw value without a tooltip. The streamed response's capture stays the redacted binary summary
([Security §14](security-auth-rbac.md#14-capture-redaction-of-sensitive-headers)).

**LIVE transcription is the fifth audio producer: `audio_second` from the INPUT PCM the gateway
received, over the byte rate the client declared and the gateway validated, on a clean end only, and it is
recorded at `POST /v1/audio/transcriptions/live`**
([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), [ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once), issue #266). The live endpoint
([API Compatibility & Inference §3.8](compatibility-and-inference.md#38-live-transcription-the-bearer-v1-endpoint-and-the-portal-websocket)) streams
audio **up** and text **down**, so the billable audio is what the client *sent*, which no response
states and no upload header describes. Unlike a streamed speech call (the paragraph above), whose
output rate is a native, unexposed property of the model and had to be learned by a benchmark, the
live input's format is **declared**: `sample_rate`, `channels` and `sample_format` are validated
(1000 to 384000 Hz, 1 to 16 channels, `s16le` or `f32le`) and used for **both** the parameters forwarded to
audio.cpp **and** the billing rate (**billing-rate ≡ forwarded-rate**), so a client cannot declare a
cheap rate while streaming audio at another. So there is **no learned rate cache and no
`audio_bytes` fallback**. The relay counts the **PCM payload bytes** it pumped into the upstream body
(never WebSocket framing), and `recordLiveUsage` (`internal/gateway/live_transcription_ws.go`)
decides the row once, when the session ends, with `(audio_second, 0)` as the default.

**Where it is recorded, and to whom it is attributed.** There is **one** place: the `/v1/audio/transcriptions/live` relay
(`internal/gateway/live_transcription_bearer.go`), whose teardown calls `recordLiveUsage` exactly once. The portal's
live-transcription WebSocket **loops back** to that endpoint, so a portal session records its row **there**, not in the
WebSocket handler, which records nothing; the ticket mint records nothing either (it is a gate and spends no admission).
The row's `req_path` is `/v1/audio/transcriptions/live` on both paths. What differs is the principal:

| Path | Principal | Row carries |
|---|---|---|
| A **bearer** client calls `/v1/audio/transcriptions/live` | the **bearer token** | `UserID`, `TokenID` and, for a service token, `ServiceID`/`ServiceName` and `ProjectID`/`ProjectName`, plus `RouteID` and `ServerID`, attributed like a buffered transcription |
| The **portal** WebSocket (the composer's live mode) | the **loopback user**: a token-less session principal of the ticket's `UserID` | `UserID`, `RouteID` and `ServerID` only, with **no `TokenID`, `ServiceID` or `ProjectID`**, exactly as a portal chat run's loopback call is attributed |

No token column is set on either, so `ValidateBillingXOR` holds, and the unit is `audio_second`, so the row reads in the
usage views and the energy tiers exactly as the other `audio_second` producers' rows do (§8.4.4).

| Outcome | `status` | `billing_unit` | `billing_quantity` |
|---|---|---|---|
| **Clean end**: the client finished its body with the terminating chunk (a bearer client; the portal's `{"type":"end"}` is turned into it by the loopback), no upstream error, the scan saw `transcript.text.done` **then** `[DONE]`, and the rate is positive | `success` | `audio_second` | PCM bytes ÷ (`sample_rate` × `channels` × bytes per sample: 2 for `s16le`, 4 for `f32le`) |
| The client's body was **truncated** (a bearer connection dropped mid-body, a portal WebSocket closed **without** `end`: the upstream body was aborted, no terminating chunk, no `transcript.text.done`) | `success` | `audio_second` | `0`, and one `Error` log line |
| The session was **reaped by the idle watchdog**: the client kept sending PCM but stopped reading the SSE, so the write deadline cut it and the watchdog cancelled the relay (the route's slot is released) | `success` | `audio_second` | `0`, and one `Error` log line |
| A mid-stream SSE `error` after a `200`, or a stream that ended without both terminal events | `success` | `audio_second` | `0`, and one `Error` log line |
| The upstream could not be reached, or answered **non-2xx** (the agent's `404`/`503`, a child error) | `error`, code the mapped provider code or `upstream.<status>` | `audio_second` | `0`, and one `Error` log line |

A session refused **before** the relay (a failed gate, a denied admission, a busy route: `503 transcription.live_busy`) moved no
byte and records **no row**.

**What the gate does and does not bound.** The completion check is a **latch** (`transcriptionStreamScan.complete()`:
`done` seen, then `[DONE]`) that the end-of-input does not reset, and the two conditions are not ordered. A truncated
body, an idle reap, a dial failure or non-2xx, and a stream that never shows both terminal events are all bounded to zero.
Whether audio.cpp emits `transcript.text.done` + `[DONE]` **per utterance, mid-stream** is **unconfirmed**; if it does,
the latch is set early and a session whose upstream then fails **after** the client sent its end can still bill clean
for all the PCM it sent. Billing only on the terminal events that follow the terminating chunk is **not
implemented** ([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), [Risks & Technical Debt §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).

The rule is the loud-zero rule of this section, never a guessed count: a session that delivered
audio and did not complete **bills none of it**, and the log line (`live transcription billed zero`,
with the request id, model, server, `end_requested`, `complete`, the byte rate and the PCM byte
count) is where the zero is explained. A dial failure and a non-2xx upstream are `error` rows so a
real backend failure is not hidden as `success` while the HTTP status says otherwise; a truncated
session, an idle reap and a post-`200` SSE error stay `success`, the way an incomplete streamed transcription does
(the streamed-transcription paragraph above). The ticket endpoint and the WebSocket handler record **no row** of
their own: the first is a gate and the second a loopback adapter.

**Voice Chat is not a new producer: each spoken turn inherits three rows from three existing ones, and the orchestrator
records none of its own** ([ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate), [Runtime View §6.1.6](../06-runtime-view.md#616-voice-chat-browser-websocket-per-chunk-live-asr-speculative-llm-deferred-commit-streamed-tts), issue #312). The
Voice Chat state machine composes three loopback calls to public `/v1` cores, each of which resolves, admits, guards and
bills for itself, so the usage rows are exactly the rows those endpoints always write, attributed to the **loopback user**
(a token-less session principal: `UserID`, `RouteID` and `ServerID`, with no `TokenID`, `ServiceID` or `ProjectID`, as a
portal chat run's loopback call and a portal live-transcription session are). The orchestrator spends no admission, holds
no slot and writes no row; neither does the ticket endpoint (a gate) or the WebSocket handler (an orchestrator).

| Leg | Core (the row's `req_path`) | How many rows | Unit and quantity |
|---|---|---|---|
| **Ears** (live ASR) | `/v1/audio/transcriptions/live` | **one per chunk** the user speaks: the relay is opened on the first admitted mic frame and closed at the chunk end, so a pause-tolerant turn of several chunks writes several | `audio_second`: the PCM piped into that chunk's relay over the byte rate of the sealed 16 kHz mono `s16le` shape, on a clean end (the end-of-input the machine sends at the chunk end); a relay torn down without it (a cancel, a leg failure, the continuation window closing on a relay that opened on silence, a dropped session) is a truncated session and bills `(audio_second, 0)` with the `Error` log line of the live section above. A **muted microphone's** relay ([ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate), issue #335) is not one of them: the mute teardown ends it with a clean end-of-input, so it bills normally for what it carried (its keepalive silence, 100 ms per 10 s, and any speech before the mute), and a relay held open by keepalive bills once, when it finally ends: cleanly only if the user unmutes into it and its next chunk ends normally, while one cut by the stream-idle watchdog or torn down by the session ending has no end-of-input and bills the loud zero (the Error log line and a zero-quantity row), so "quiet" there holds toward the browser only |
| **Brain** (LLM) | `/v1/chat/completions` | one per speculative run that reached the LLM leg: **a run the user's resumed speech cancelled still bills** the tokens it produced | token-metered, exactly a portal chat run's row (the token counts, with `billing_unit` empty) |
| **Voice** (TTS) | `/v1/audio/speech` (streamed) | one per spoken section of a run that reached the TTS leg (since phase 2 a leg can start while the LLM is still streaming, and it synthesizes a `<speak>` section rather than the whole answer when the answer carries one, [ADR-079](../09-architecture-decisions.md#adr-079--voice-chat-phase-2-a-spoken-summary-marked-by-a-speak-tag-in-the-stream-is-spoken-concurrently-while-the-detail-streams-under-an-editable-per-thread-voice-prompt-with-a-per-answer-language); since phase 3 each section is its own streamed call, so a multi-section answer writes several of these rows, while the no-section whole-answer fallback writes one, [ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt); since issue #337 a section whose first attempt the speech endpoint refused or failed and that was then retried writes an error row with quantity 0 for each such attempt, and only the attempt that streams carries a billed quantity; a failed loopback dial and a principal rate-limit `429` record no usage event, so a retried one writes no row) | `audio_second` over the benchmark-learned byte rate, or `audio_bytes` while that rate is uncached ([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)); a run cancelled mid-synthesis is the streamed call's client-disconnect row, an error row with quantity 0 (above) |

What is deferred in a voice run is **persistence**, not metering: a speculative run that is cancelled writes nothing to the
chat, but the LLM tokens it produced are billed by the chat core. TTS audio is billed only when the synthesis completed before the cancel: a speech stream cut mid-synthesis is the speech core's client-disconnect error row with quantity 0 (the table above). The three rows read in the
usage views and the energy tiers as ordinary transcription, chat and speech usage of the user (§8.4.4); no new unit and no
new metering model was introduced, and there is no per-conversation grouping column, so the rows of one conversation are tied
only by user, route and time.

**A section re-synthesis writes one speech row of its own, outside any conversation** ([ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt), issue #324).
`POST /api/portal/voice-chat-synth` (the portal's way back to a spoken section whose stored audio was pruned) runs the speech core's own
relay (`inferencePreflight`, then `relaySpeech`) for the caller, so the row is exactly that core's and nothing is added to it: one per call,
`audio_second` from the upstream's `X-AudioCPP-Audio-Duration-Ms` header (the request is a one-shot, non-streamed one), with `req_path` the
portal route the browser called (`/api/portal/voice-chat-synth`; the provider path is the upstream's `/v1/audio/speech`), attributed to the
session user with no `TokenID`, as the Voice leg's rows are. The endpoint itself, like the ticket, writes none and introduces no unit.
Nothing it produces is stored, so replaying the same section again writes another row; it reads in the usage views as ordinary speech
usage of the user (§8.4.4).

**The QUANTITY, unlike the unit, is response-sourced — and that is not a
contradiction of the rule above.** The rule forbids deriving the *unit* from
the response, because a zero `provider.Response` on a failed request would
assert token-metering about a request that was not token-metered. The quantity
is the opposite kind of value: it is a *measurement*, and the only honest
source for "how many images were produced" is the response. `n` states what was
**asked for**; `data[]` states what was **produced**; a partial upstream
failure makes the two differ, and billing the request is the one place that
difference must not be papered over. So `billing_quantity` is taken from the
response, and only when the full body reached the client without error —
`status == "success"`: upstream 2xx, no idle timeout, no client disconnect, no
copy error. Every other outcome leaves it `0`, asserting nothing about
production.

Three properties of how that count is obtained are load-bearing:

- **It is a byte-scan of the streaming response, not a parse of `data[]`.**
  `imagesDataCounter` (`internal/gateway/images_handler.go`) is fed from the
  copier chunk by chunk, keeping only a small bounded carry across chunk
  boundaries, and it counts occurrences of the `"b64_json"` **key**.
- **It is deliberately independent of `captureMaxBytes`.** Reading `data[]`'s
  length off the capture tee would be the obvious implementation and it would
  **under-report on exactly the responses that matter most**: base64 inflates
  the payload by roughly a third, so a single modest image already runs to
  hundreds of KB and an `n > 1` response is a multiple of that, well past the
  1 MiB cap — a silently truncated buffer would yield a plausible, low count.
  The counter is fed before the cap check, for the same reason `usageScanner`
  is (§8.4.3).
- **The key/value distinction is checked, not assumed.** `"b64_json"` is also
  the canonical *value* of `response_format`, so the identical quoted bytes
  appear in any request-echoing field an upstream cares to emit. Quoting alone
  rules out only a chance match inside base64 data (that alphabet emits no `"`
  byte); what separates a key from a value is the **colon** that must follow
  it, with the decision deferred across a chunk boundary rather than guessed
  when the window runs out.
- **One residual the key check cannot close, recorded rather than implied.**
  The count is of `"b64_json"` used as a **key**, anywhere in the response — not
  of `data[]`'s entries, which would require parsing a body this path
  deliberately does not parse. The request body reaches the upstream unexamined
  (§3.4 of [API Compatibility & Inference](compatibility-and-inference.md#34-openai-images-generations)
  validates `prompt`, `model`, `response_format` and `stream` and nothing else),
  so a client is free to send a top-level request key *named* `b64_json`; an
  upstream that echoed request parameters back **as keys** would then produce one
  key occurrence that is not a produced image, and the row would over-count by
  one. It is left open knowingly: `sd-server`, the only backend this endpoint is
  built against, echoes nothing, and the alternative is parsing megabytes of
  base64 to close a one-off over-count that requires a deliberately odd request
  and a cooperating upstream.

**A 2xx images response that counts zero is logged at `Error`.** The pair has
no "unknown" representation to fall back on, so a row reading
`(image, 0)` on a successful relay is indistinguishable from a genuine empty
`data[]` — a malformed body, or a response shape this relay was not built
against, would both look like "produced nothing". Rather than record that
silently, the relay makes it loud, with the request id and the honest
(uncapped) body size, which is the same posture `recordUsage` takes on an XOR
violation: never let an unmeasurable case pass as a measurement. The
`response_format` restriction in §3.4 exists partly to shrink this failure
mode's reachable surface in the first place.

### 8.4.2 Query, stats, groups, time-series

`usage.Store` (implemented by `usage.Recorder` in-memory and a SQL store behind the
same `dialect` seam) exposes:

- **`Query`** — filtered/sorted/paginated rows (`/api/portal/usage/events`): free-text,
  per-column filters (model/server/session/content-type/provider-path/...),
  numeric range filters over a whitelisted column set (`UsageNumericColumns`), exact
  drill-down pins (`ServerExact`/`SessionIDExact`/`ModelExact`/`ProjectIDExact`) used
  to expand a folded group back into its member rows. The `created_at` bounds
  `time_from`/`time_to` (both inclusive) accept RFC3339 or a zoneless
  `datetime-local` form, which the server reads as UTC. The Activity page shows
  `created_at` in the browser's local time, so it sends the bounds typed in its
  custom range and `created_at` column filter as UTC instants of that local wall
  clock (`localBoundToUTC`), the upper one extended to the end of its last minute.
- **`Stats`** — tile totals (`total_requests`, `error_count`, token sums,
  `total_energy_wh`, `non_token_requests`) plus Sturges-binned histograms
  (`ComputeHistogram`, 5–20 bins, P50/P95/P99) of prompt/completion
  tokens-per-second over the **non-zero** values only
  (`/api/portal/usage/stats`).
- **`UsageGroups`** — folds the filtered set by `session|server|user|token|model|
  service|project` into `(key, host)` buckets (`/api/portal/usage/groups`); the
  portal layer (`service_usage_groups.go`) folds by key across hosts and
  cost-weights each host's energy by that server's resolved price. Each bucket
  also carries `NonTokenRequests`, folded by plain summation.
- **`TimeSeries`** — buckets events into `[connections, concurrency,
  prompt/completion tokens-per-second, energy_wh]` per bucket
  (`/api/portal/usage/timeseries`); `Connections` attributes to the bucket
  containing `CreatedAt`, while `Concurrency` counts every event whose own
  `[CreatedAt−LatencyMS, CreatedAt]` window overlaps the bucket — the same
  request-window model the energy engine uses (§8.4.4). A pathological
  window/bucket combination is defensively **coarsened** (never truncated) to stay
  under 5000 buckets, so the reported `bucket_seconds` may exceed what was asked
  for but the full requested window is still covered.
- A `usage.Broker` (`broker.go`) is a payload-free fan-out: any write calls
  `Publish()`, and every SSE subscriber (`/api/portal/usage/events`) just re-fetches
  its own scope — no data crosses a user boundary through the broker itself.

**Mixed billable units are DISCLOSED, not folded.** A token sum over a
population that contains non-token rows (§8.4.1) is correct for the
token-metered *subset* and silently misleading about the rest, so the answer is
a count rather than a different aggregate: `NonTokenRequests`
(`non_token_requests` on the wire) on `usage.StatTotals` and
`usage.GroupBucket`, plus `non_token_requests_24h` on
`portal.DashboardMetrics`. Only **one** of the three counts in SQL:
`UsageGroups` adds a
`sum(case when billing_unit <> '' then 1 else 0 end)` to its existing
aggregate list (`store/sqlite_usage.go`). `StatTotals.NonTokenRequests` and
`DashboardMetrics.NonTokenRequests24h` count **in Go** instead — the former over
the `billing_unit` column the `Stats` query already fetches per row
(`store/sqlite_usage.go`, mirrored in the in-memory `usage/recorder.go`), the
latter over the events `Dashboard` walks anyway (`portal/service.go`). The
semantics are identical in all three: every one tests against the empty
sentinel, never against a list of known units, so a unit a future backend
invents is classified the same way everywhere. Two
things deliberately did **not** change, and both are load-bearing
([ADR-041](../09-architecture-decisions.md#adr-041--a-billable-measure-is-a-unit-quantity-pair-never-a-scalar)):
the `GROUP BY` clause is untouched, because folding by `billing_unit` would
change every existing grouped row's identity; and `billing_quantity` is
**never summed at group level**, because a sum of images plus seconds plus
tokens has no dimension.

The portal renders that in **two** rules, and they are different rules over
different inputs — conflating them is the easy mistake, because both produce an
em dash:

- **Per ROW: a two-state rule**, keyed on that one row's own `billing_unit` and
  reading no count at all. Tokens either apply to the row or they do not: the
  value, or an em dash with a tooltip. There is no "mixed" state, because a
  single row has one unit.
- **Per AGGREGATE: the three-state rule**, keyed on `non_token_requests`
  against the population size. All rows token-metered → the number; none → an
  em dash; a mixed population → the number followed by `*`, meaning "correct
  for the token-metered subset". Both exceptional states carry a tooltip
  saying what the marker means — a bare `*` an operator cannot interpret is
  barely better than the wrong number it replaced. An **empty** population
  renders the number, not a dash: "no rows at all" is not "tokens do not apply
  here".

**The aggregate rule is centralised; the row rule is not.** One shared
component, `gateway/frontend/src/components/TokenAggregateValue.tsx` over
`billingUnit.ts`'s `tokenAggregate`, carries the three-state rule and its
tooltips for all **four** aggregate surfaces — the grouped table's own row
cells, the four Activity stat tiles, the Dashboard 24h tile, and the
ProjectsView rollups (rows and total) — so a change to the rule or to its
wording lands on all four at once. The per-row two-state rule is instead
applied at each row-rendering site, and there are **three** of them, each with
its own inline `Tooltip`: `ActivityTable.tsx`'s `tokenCountCell` (the
Activity list's token cells), the inline conditional in `ActivityGroups.tsx`
that renders a folded group's **expanded member table**, and the live
output-tokens cell of `ActiveRequestsPanel.tsx` (§8.4.3), which reads the in-flight
row's own `billing_unit`. All three carry the tooltip today; none is reached by
editing `TokenAggregateValue`. A maintainer changing row-level behaviour has to
change all three, and `isTokenMetered` is the only thing they share.

This is the converse of §8.4.3's live-counter rule that a measured zero must
read as `0` — here a not-applicable zero must never be indistinguishable from
a measured one, which is also why `formatEnergyWh(0)` now renders an em dash.

The `energy_source` and `billing_unit` cells render as chips showing the **raw
wire value**, with an explanatory tooltip keyed on the full enum value in both
UI languages; a value this build does not recognise gets the chip and **no**
tooltip, because silence is honest where a guessed label would not be. The
`billing_unit` and `billing_quantity` columns ship **hidden**, revealed from the
Activity column menu: only the image, speech and transcription endpoints write a unit
(#71, #68, #69), so on traffic without them every
row is token-metered and both cells read as an em dash. The disclosure count and both
rules were in place *before* the first producer, which is
the point — they are what makes a non-token row readable on arrival
instead of silently wrong.

### 8.4.3 Running connections (active requests)

`activeRegistry` (`active_requests.go`) is a separate, purely volatile, in-memory
set of in-flight requests (`ActiveRequest`) — the "running connections" live view.
Every `Add`/`Remove` pokes the same `usage.Broker`, so the Activity view's SSE
stream refreshes on both request start and completion, without ever exposing a
payload.

An `ActiveRequest` mirrors the usage event's model-name fields, so the same
three-stage trace described in §8.4.1 (`requested_model` → `model` →
`provider_model`) is readable *while* a request is still running, not only after
it completes. In the running-connections table `requested_model` and `model` are
visible by default — matching the completed-requests table — and
`provider_model` is an opt-in column.

**The live output-token count is an opt-in column too**
(`Generated (live)`), one of the six this panel ships hidden: on a profile that
has never changed its columns the count described further down is real, arrives,
and is invisible until the operator reveals it from the column menu. Two stored
preferences bypass that default, and they are independent. A stored HIDDEN
SET — written by hiding or showing any column here — cannot mention a column
added after it, so such an operator sees this one already **visible**, in its
catalogue position between the live rate and TTFT. A stored ORDER — written
only by reordering, or by a reset performed before this column existed — is
the one that puts a later column at the END of the row. Column settings are
per user profile, so two operators on one gateway can legitimately see
different panels, and the menu's reset restores both defaults.

**The live row carries its billing unit, so a non-token request is not shown a
token count.** `ActiveRequest.BillingUnit` (JSON `billing_unit`, always sent, `""`
for a token-metered request) is set at **every** registration site: the non-streaming
chat path, the streaming chat path (`beginStream`) and the native-passthrough path —
all three from the `billingUnitFor(apiFlavor)` chokepoint the completed row uses, the
last being the shared site for images generations, image edits, speech and **buffered**
transcription — plus the **live transcription relay** (`relayBearerLiveTranscription`,
run by both the bearer `/v1/audio/transcriptions/live` and the portal WebSocket's
loopback), which registers a streaming row and sets `audio_second` **directly** rather
than through `billingUnitFor`, exactly as it bills: a live session is always metered in
`audio_second` whatever its resolved API flavor. It is
the in-flight twin of the completed row's field, and it is populated for **every**
flavor, chat included (`""`), rather than only the non-token ones, so the portal
never has to guess a missing field. The Active Requests panel applies the per-row
two-state rule to its (opt-in) `Generated (live)` column from it: a row whose unit is
not `""` shows an em dash with the "not token-metered" tooltip, a token-metered row
beside it still shows its count, and a non-token row's zero is **not applicable**
rather than "nothing reported yet" (an image, speech or transcription request has no
usage scanner, so its other live fields are the "not measured" values too). Before the
field existed the column printed the
same dash for an image, speech or transcription request, but with no explanation, so the delta is
the tooltip; a gateway older than the field reads as token-metered
([HTTP API Surface](../reference/api-surface.md#live-per-request-progress-apiportalusageactive),
[ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)).

**Live tokens/sec and TTFT.** Two more values ride the same `ActiveRequest`: a
per-request output-tokens/sec figure and a time-to-first-token (TTFT), both
resolved from a `requestProgress` (`request_progress.go`) — a small struct of
atomics reached by *pointer*, never a field of the value type `activeRegistry`
copies on every `Add`/`Snapshot`/`ServerActivity` call. It is written by the
single goroutine that owns the stream and read lock-free while the DTO is
built; keeping the counters off `ActiveRequest` itself is what lets the routing
hot path (`ServerActivity`, called repeatedly per candidate inside
`routing.Resolver`) go on copying the struct by value without a per-token
write lock.

The governing rule is structural, not merely a documentation promise:
`tokens_per_second` is only ever computed from an output-token count the
upstream itself reported *exactly* (`liveProgressDTO`, `request_progress.go`)
— there is no code path that derives one any other way. Counting streamed SSE
deltas as tokens was considered and rejected: an agent turn that is pure tool
calls emits no text delta at all (the provider's stream loop forwards a text
event only when the delta carries non-empty content or reasoning; tool-call
argument fragments accumulate silently and surface only once the stream ends),
so counting deltas would undercount such a turn by close to 100%; speculative
decoding lands several tokens per delta, which undercounts by an amount that
depends on the upstream model; and the Go backend has no tokenizer to count
correctly by any other means. When no exact
count has been seen, the row shows the same shared "never measured" em dash
(`formatMetric`, `shared/format.ts`) the rest of Activity uses for a metric
that was never measured, never a derived zero.

Every row also carries `tokens_per_second_source`, always sent (never
`omitempty`, so "not measured" is explicit on the wire rather than inferred
from an absent field) and exactly one of three values:

- `upstream` — the inference server reported the rate itself (llama.cpp's
  `timings.predicted_per_second`, attached to every chunk once mid-stream
  progress is requested).
- `gateway` — computed here, output tokens over elapsed seconds since the
  first content delta, and only ever over the upstream's own exact count
  (vLLM reports an exact running `completion_tokens` but no rate of its own).
  The window has a floor of 50 ms (`minGatewayRateWindow`,
  `request_progress.go`): a poll landing microseconds after the first
  delta would divide an exact count by ~0 and render an absurd figure for one
  poll, and the row simply keeps the em dash it was already showing. The same
  constant now floors two more sites that divide an exact output-token count
  by a wall-clock window: the native-passthrough derived rates below (Anthropic
  and the OpenAI Responses shape), and
  the benchmark runner, whose copy of this guard matters more than either —
  see "a recorded rate is a routing input" further down.
- `""` (empty) — not measured.

Because a *measured* value must never be mistakable for a measured zero, the
live rate cell renders `<0.1` for a positive rate below the column's
one-decimal resolution instead of `0.0` (a real 1-token/25s sample). That is a
rendering local to this column, not a change to the shared `formatMetric`
contract, whose fixed decimals other columns parse back as numbers to sort.

**Exactly four states produce an empty `tokens_per_second_source`**, and no
single cause is shared by all of them — which is why the portal's tooltip for
that cell (`activityLiveTpsNone`, `i18n.ts`) names none:

1. the request carries no `requestProgress` at all — every non-streaming call
   and every *buffered* native-passthrough one (below) reach this through the
   same nil branch, not through two;
2. a counter exists but no content frame has landed yet, so there is no
   generation window to measure over and no TTFT either;
3. the first-content stamp exists and no frame has reported a figure of any
   kind yet;
4. the first-content stamp exists and an **exact count has already arrived**,
   no upstream rate arrived with it (an upstream-reported figure is checked
   first and would win), and the window since that stamp is still under the
   50 ms floor.

State 4 is why the tooltip's second clause denies the *derivation* rather than
the count's existence: on that row an exact count really is present, so a
sentence saying there is none would be false there. `i18n.test.ts` pins this by
banning the phrase in both locales — and **that ban is honest only because
`minGatewayRateWindow` exists.** Remove the floor and state 4 disappears, every
remaining empty-source row carries a zero count, and the banned phrase becomes
true. The constant is Go and the assertion is TypeScript, so nothing structural
can couple them across that boundary; this paragraph is the coupling. Anyone
deleting or lowering the floor must revisit that test and both locales of the
string with it.

**The panel's "an absent cell is an em dash, a measured zero reads as `0`" rule
is trivially satisfied for these two cells, because the wire cannot express a
measured zero for either.** `liveProgressDTO` never returns a rate of 0
alongside a non-empty source: the `upstream` branch is taken only for a
positive reported figure, and the `gateway` branch only for a positive count
over a window at or above the floor. So a rate of 0 always means "not measured"
and always arrives with the empty source that says so. A TTFT is clamped at 0
when the first-content stamp precedes `StartedAt`, which collapses into the
same 0 the absent case uses — there is nothing downstream that distinguishes
them, and nothing to distinguish. This is a property of the two quantities, not
a gap left open.

**Native passthrough is on this panel too, and what it can honestly show is
per-flavor.** A **streaming** `proxyNative` request allocates its own
`requestProgress` and hands the pointer to both the `ActiveRequest` and the
response's `usageScanner` (`native_passthrough.go`,
`passthrough_usage_scan.go`). The scanner publishes each relayed frame's OWN
reported facts through the same `observeDelta` the translate path uses — a
first-content timestamp, the upstream's own cumulative count, the upstream's own
rate — and derives nothing itself, so `liveProgressDTO` stays the feature's
single derivation and there is no second one to drift against. A **buffered**
passthrough response deliberately gets no counter (state 1 above: nil, not an
allocated permanently-zero struct), because the whole body arrives as one
payload, no first-content stamp can form, and a "TTFT" measured off it would be
the total request duration wearing another quantity's name.

Every cell below is about the **mid-stream** row, which is the point of the
feature:

| | `anthropic_messages` | `openai_responses` |
|---|---|---|
| TTFT | yes — the first `content_block_delta` stamps it | yes — the first of `response.output_text.delta` / `response.reasoning_text.delta` / `response.reasoning_summary_text.delta` / `response.function_call_arguments.delta` stamps it |
| output tokens | yes, from the first `message_delta` on: it carries the message's cumulative `usage.output_tokens` | **yes, once the outgoing body carries `timings_per_token`** — those partials then carry llama.cpp's own `timings.predicted_n`, and that is the count. The column that renders it ships **hidden** and is revealed from the panel's column menu (the column inventory at the top of this section). Without the flag there is no mid-stream source at all: the `*.delta` partials carry no usage object, and counting deltas as tokens is the option this feature already rejected above. **It is an UPSTREAM count, not a count of what the client has received.** It advances only on the partials that happen to carry a `timings` object, so the series is monotone but **not contiguous** (a measured run ran 1…27 on the reasoning deltas, then 30, 31, 32 — two tokens generated across frames that carry no `timings`), and mid-stream it can trail the terminal `response.usage.output_tokens` by a token or two. That is why it travels in a field of its own (`inference.Usage.LiveOutputTokens`, never `OutputTokens`) and reaches the live counter only: the recorded row, `usage_events`, the Activity totals, the usage timeseries and the rate limiter are all built from the accumulator and never see it. **No test may assert equality between the last partial count and the recorded total** — such a test passes on cap-truncated data, where both numbers are the cap, and fails on a naturally ending generation. |
| rate | derived over the window from that exact count, labelled `gateway`; llama.cpp attaches no `timings` object to any Anthropic frame, so the derivation is the only source, exactly as for this flavor's recorded rate further down | mid-stream when the outgoing body carries `timings_per_token` — the **client's own**, or the one the **operator's** per-endpoint opt-in injects — and then labelled `upstream`: a `timings` object attached by the upstream to a PARTIAL frame is the only upstream source, and the gateway reads one off whatever partial carries it. A `gateway`-labelled rate is reachable here too since this flavor gained a mid-stream count, in the narrow window where a timings-bearing partial carries a `predicted_n` but a `predicted_per_second` of `0.0` — the measured series opens at exactly that, and only a positive rate is stored, so the earliest flagged partials give the row an exact count and no rate, and the feature's one derivation runs over that count. That is accepted and pinned rather than suppressed: the structural invariant is that a gateway-derived rate is only ever computed over an **exact upstream count**, and `predicted_n` is exactly that, so suppressing it would mean inventing a per-flavor exception inside the single derivation this feature has. That llama.cpp's Responses implementation does attach one is now MEASURED, not carried over from its chat streams: on the operator's deployment (build `b10448-ad1de39e0`, § "the bias … are measured" below) a flagged request measured DIRECT to the runtime router had 39 of its 48 frames carry a top-level `timings` object, on `response.reasoning_text.delta` and `response.output_text.delta` alike — one build on one deployment, not a general guarantee. Either way the flag is the only thing that can put an UPSTREAM-reported rate on this cell mid-stream: **the same prompt replayed WITHOUT the flag produced exactly one timings-bearing frame** — the terminal one, which is the next paragraph's subject, not this cell's. (A replay, not the same request: a request either carried the flag or it did not.) |

**The Responses column's terminal frame is a different answer from its
mid-stream one, and it is not suppressed for arriving late.**
`response.completed` carries the upstream's own final
`response.usage.output_tokens`, and that count IS published — the Responses
branch of `isTerminalUsageFrame` is load-bearing for the live column, not only
for the recorded row — so the count, and a rate alongside it, appear on the
still-active row for the short window between that frame and `proxyNative`'s
deferred `Active.Remove`. The honest one-line reading of the column is
therefore "nothing to show mid-stream unless the body carried
`timings_per_token`", not "nothing to show" — and since the Responses
live-timings opt-in, the operator is the second of the two parties who can put
it there. **Which label that rate carries is the upstream's choice,
and on llama.cpp it is `upstream`, not `gateway`.** The terminal
`response.completed` frame is one of the three shapes llama.cpp bolts a
`timings` object onto, with no dependence on `timings_per_token` — that flag's
subject is the PARTIAL frames, under the caveat the rate cell above states (see
also "One verdict is OBSERVED off relayed traffic rather than fetched from a
document" further down, which keeps the Responses stream/non-stream pair apart
for exactly this reason). `mergeResponsesUsage` lifts that frame's
`predicted_per_second`, `publishProgress` passes THIS frame's rate through,
and `liveProgressDTO`'s `upstream` branch is checked before its window
derivation, so it wins. A `gateway`-labelled rate on that
cell is what an upstream whose terminal frame carries no `timings` of its own
produces instead. Either way there is no reason to hide the terminal figure for
the seconds it is visible: the count is the upstream's own and the rate is a
real measurement over the real generation window, which is the same argument
the Anthropic column rests on throughout its stream. The asymmetry between the
two columns is the design, not a shortfall to be papered over, and both rows
are pinned in both directions (`passthrough_progress_test.go`) — the value
where one exists and the explicit absence where none does — so a later change
cannot quietly satisfy the Responses column by counting deltas. The terminal
cell is pinned for both upstreams, and pinning it is also what makes "a delta
is not a token" testable at its sharpest: with the upstream's exact count on
the row, a delta-derived contribution added to it shows up as a wrong number
rather than merely as a number where there should be none.

**Two rules on this path must survive any later change.** Neither is enforceable
by shape, so tests pin both:

- **`timings_per_token` is added to a relayed body only where the operator asked
  for it, and never over a value the client set itself.** It is the one request
  parameter the gateway adds on this path on the operator's behalf, and the
  second of the three body edits `proxyNative` makes — the others being the model
  rewrite and the reasoning-effort rewrite onto the mapping's levels as
  `chat_template_kwargs` on a covered target's JSON relay ([API
  Compatibility & Inference
  §9.2](compatibility-and-inference.md#92-per-model-reasoning-levels)).
  `wantsResponsesLiveTimings` (`responses_live_timings.go`) is the whole of what
  the operator's CONFIGURATION permits, and it answers true only when **all
  five** of these hold:
  1. `Target.ResponsesLiveTimingsEnabled` — the operator's per-endpoint opt-in,
     resolved spec-over-application, the same precedence `responses_mode` uses
     ([API Surface](../reference/api-surface.md#api-variant-endpoint-modes-responses_mode--messages_mode));
  2. the effective upstream kind is `llama_cpp`. For a `server_agent` target that
     is `Target.LiveProgressSpecType`; `Target.Provider` holds the literal
     `server_agent` there and is the wrong field to read;
  3. the request is the **Responses** flavor — the *fine* flavor, taken as a
     parameter, because `Target.APIFlavor` is the coarse one (`openai`,
     `anthropic`, `openai_images` or `openai_audio`) and cannot tell `/v1/responses` from
     `/v1/chat/completions`;
  4. the request is **streaming** — a buffered body has no partial frames to
     time, and gets no live counter either;
  5. the stored live-progress verdict is not an explicit `"unsupported"`.

  Point 5 is a **veto, not a requirement.** Requiring a *positive* verdict would
  make the switch silently dead wherever the capability probe never ran, which is
  the worst failure available to a control an operator has deliberately switched
  ON; and within llama.cpp a positive verdict allows nothing the veto has not
  already allowed. The verdict's vocabulary is load-bearing:
  `Target.LiveProgressSupport` speaks `""` / `"supported"` / `"unsupported"`, so
  a veto written against the capability row's own `"no"` would never fire. Point
  2 re-checks the **kind** rather than trusting the portal's write rule, because
  the store is policy-free by design — its parity fixture deliberately seeds a
  `true` on an incapable row — so a restored dump or a direct write can produce
  one the request path must not act on.

  A **sixth** condition is ANDed at `proxyNative`'s call site rather than folded
  into those five: `liveProgressRejectedFor` must say that THIS process has not
  already seen the upstream refuse the parameters. The split is deliberate and
  load-bearing in both directions. The predicate stays a pure function of
  target + flavor + stream — no clock, no store, no memo — which is what makes
  its table test (`TestWantsResponsesLiveTimings`) a statement about the whole of
  the configuration rule instead of most of it; and an observation belongs in the
  memo rather than in the predicate because it EXPIRES (5 minutes) where a stored
  verdict does not, so an upstream replaced behind the same mapping starts being
  asked again without a gateway restart. Read together: the five are what the
  operator permits, the sixth is what this process has learned. The construction
  is copied from `internal/provider`'s own guard, `wantsLiveProgress(target) &&
  !c.liveProgress.rejects(target.RouteID)` — whose fourth check this path
  silently dropped for two releases, exactly as the gate's own doc comment
  predicted a caller would — and the memo is the very same object, reached
  through the exported `provider.LiveProgressRejectionMemo` seam, which is what
  makes the two endpoints agree (below).

  A client that sent `timings_per_token` **itself** — `true` or `false` — has its
  body forwarded unchanged: the injection tests for the key's *presence*, not its
  value, because llama.cpp was measured treating an explicit `false` exactly as
  it treats an absent key (§ "the flag's effect reproduces" below). Overwriting
  an explicit client `false` would be the silently rewritten client request this
  path refuses to be; the accepted cost is that such a client makes the
  operator's switch ineffective for its own requests, with nothing on the panel
  explaining why.

  **Nothing retries without it, and the refusal is now learned once rather than
  re-earned every request.** An upstream that rejects the key answers the
  client's request with its own 4xx — that request is not retried, and this
  design still declines to build a retry. What changed is what happens NEXT:
  when the gateway INJECTED the key and the upstream answered
  `provider.SchemaRejectionStatus` (400 or 422 — the same class the translate
  path's retry uses, and nothing wider, because a 401, 404 or 429 would blame the
  key for a refusal it had no part in and this path has no retry to discover the
  mistake), `proxyNative` records the rejection through the shared memo and says
  so at **Warn**, which is on at the default log level. So both endpoints stop
  asking this mapping until the memo's TTL expires, and the residual narrows from
  "a 4xx for every request on that application" to "the first request per serving
  mapping per TTL" — plus any requests already IN FLIGHT when that refusal is
  recorded, since the record is written only once the upstream response arrives,
  and again after a gateway restart, the memo being in-process and holding at
  most 1024 entries. The Warn line reports what was OBSERVED (a 400/422 answered
  to a body that carried the key) and deliberately does not assert that the key
  CAUSED it: every other field of a passthrough body is the client's, so an
  over-length prompt earns a 400 that satisfies both guards, and a diagnostic
  that names a false cause is worse than the silence it replaced. Suppressing on
  that evidence is still right, because the memo records a self-healing NEGATIVE
  whose worst case is a missing advisory number for one TTL. Recording is guarded
  on the gateway having actually injected:
  a refusal a client's own `timings_per_token` earned says nothing about the
  gateway's key, and attributing it would cost an uninvolved mapping its live
  figure.

  **One memo, two endpoints.** The record lands in the same `liveProgressMemo`
  `CompleteStream` consults, so a refusal learned on `/v1/responses` also stops
  `/v1/chat/completions` sending its parameter PAIR, and one learned by
  `CompleteStream`'s retry stops this path injecting. In production that sharing
  is automatic rather than arranged: one `OpenAICompatibleClient` is registered
  under every OpenAI-compatible provider key inside one `Multiplexer`, and
  `dispatchProxyNative` and `dispatchCompleteStream` resolve the same
  `clients[target.Provider]` entry. It is sound for the same reason the memo is
  safe at all — it records NEGATIVES only, a stale negative costs at most the
  "never measured" em-dash, and the TTL undoes it. The two paths do not send the
  same parameters (translate sends `timings_per_token` **and**
  `stream_options.continuous_usage_stats`, passthrough only the former), so a
  translate-learned rejection is slightly over-broad here; that direction is
  deliberate, because it loses a display figure and never a request. Two cases
  neither suppress nor heal: a target with an empty `RouteID` is never memoized
  (the probe- and benchmark-built targets), and a provider whose client lacks the
  optional seam reads as "nothing recorded" — which is the behaviour this gate
  had before the seam existed, never an unexplainable refusal. That residual is measured-small rather than
  overlooked: on the build this was measured against, `/v1/responses` answered a
  request carrying an entirely fabricated top-level key with an ordinary
  completion, and llama.cpp's request schema is pull-based, so a key nobody asks
  for is never inspected. The blast radius is one application, and the operator
  switches it off on whichever surface owns the endpoint — the model's **runtime
  spec** for a `server_agent` model, since the resolver takes the spec's stored
  value over the parent application's whenever a spec exists and the application
  form offers no switch for that type; the application itself otherwise. The
  failure is immediate and visible rather than silent. What makes it *diagnosable* is the log field in the
  next paragraph, not the capture.
- **The in-flight figure is display only.** The END-of-request rate still feeds
  an opted-in mapping's throughput EWMA (`UpdateMappingOpportunisticMetrics`,
  read back by the scorer and by a model group's `MinTokensPerSecond` gate —
  see "a recorded rate is a routing input" further down), but an in-flight
  sample is measured over a shorter, mid-generation window and would not
  self-correct once blended there. No routing or EWMA write originates from this
  path, and the test asserts that on the CALL COUNT with the opt-in switched on,
  because an extra write carrying an identical-looking value would otherwise
  hide.

  What the opt-in does change is **which traffic** reaches the end-of-request
  feed at all. A flagged stream carries per-frame rates where an unflagged one
  carries none, including the truncated stream that ends cleanly at 200 with no
  `response.completed` — recorded `status = "success"`, so its last reported rate
  is a routing input like any complete stream's (see "A response with no
  authoritative frame records the LAST rate its own frames reported" further
  down). The operator's switch, not only a client's own body, now selects
  requests into that population. The recorded figure is still the rate the stream
  reported rather than the generation's peak, and must stay that way.

**While the switch is on, the recorded request body is not the body that was
sent.** The payload capture on this path records the **client's** bytes —
`buildCaptureInput` is handed the raw client body, never the body `proxyNative`
built — and that has already diverged from the upstream bytes since long before
this feature, because `rewriteModelField` re-serializes the whole object whenever
a provider-model override applies. The injected `timings_per_token` widens the
divergence from cosmetic to semantic. Changing what is captured is deliberately
out of scope here: it is a behaviour change for **every** passthrough request and
would put the internal provider model name in front of the tenant. What closes
the operator's gap instead is the **request log**, at two levels, and the
distinction between them matters because the first one alone was not enough:

- `proxyNative`'s per-request `inference request (native passthrough)` **debug**
  line carries `timings_per_token_injected` in both directions, for every
  request. It answers "did the gateway add a key on this request?" — including
  the false cases, which are what an operator debugging "the switch is on and
  the panel is still blank" actually needs. But it is DEBUG, and
  `OP_AI_GATEWAY_LOG_LEVEL` defaults to `info`, so in a default deployment it
  says nothing until the level is raised (the portal's Logs view can do that
  live).
- The refusal itself is a **Warn** line, on at that default level, emitted only
  when the gateway injected the key and the upstream answered 400/422. It names
  the `route_id` and the `status`, and says that nothing was retried and that the
  mapping is suppressed until the memo expires. So the operator holding an
  unexplained upstream 4xx has one grep that works out of the box, rather than
  one that first requires knowing to turn Debug on. Warn is this package's level
  for a refusal with a nameable cause, and it is a SEPARATE conditional line
  rather than a promotion of the per-request one, which would be per-request
  spam. It is also distinct from `nativeTerminalStatus`'s own upstream-error
  Warn: that one reports the status, this one reports the cause and the remedy.

No wire change, no DTO field, nothing tenant-visible. The panel gains no "we
asked" state either: when the key is injected, the request succeeds and no
partial carries `timings`, the row is byte-identical to one where nothing was
injected — and the panel's job is to report the number and where it came from,
not who asked for it. That decision stands; the case #81 said to revisit it on
is the 4xx, and what it got is the Warn line and the memo entry above rather
than a panel state.

**What this surface does and does not distinguish**, since the tooltip's refusal
to name a cause is easy to mistake for a missing field. `provider_path` **does**
separate native passthrough from translation: it rides the same DTO and differs
from `req_path` exactly when translation is happening (`ActiveRequest`,
`active_requests.go`), and the panel offers it as an opt-in column. What nothing
on the DTO records is whether **anyone** asked for mid-stream timings — neither
the client's own `timings_per_token` nor the operator's opt-in that injects it —
and on the passthrough Responses path that is precisely the axis an absent rate
turns on. So the tooltip is not claiming that passthrough and translation are
indistinguishable here; it is that no flavor-plus-mode combination narrows the
absence to a single cause.

**Whether the two parameters are sent is a three-layer rule, ordered by the
quality of the evidence: observation beats prediction, prediction beats
guessing.** Getting an exact mid-stream count at all needs two extra
parameters on the *gateway-built* streaming request body: `timings_per_token`
and `stream_options.continuous_usage_stats` (`openai_compatible.go`'s
`CompleteStream`). `wantsLiveProgress` (`live_progress.go`) decides, per
request, in this order:

1. the mapping's PERSISTED verdict (`Target.LiveProgressSupport`, filled by
   `targetFrom` from `MappingCandidate.LiveProgressSupport` — the mapping's
   `live_progress` capability row, below) is `"unsupported"` — never send.
   This is either an observed upstream rejection or a verdict copied from one;
   no shape guess outranks it.
2. the persisted verdict is `"supported"` — always send, for the same reason
   in reverse.
3. the verdict has never been determined (`""`) — fall back to
   `liveProgressUpstreams`, the SHAPE clause: send only when the target's
   application type genuinely implies a tolerant upstream. That map is keyed
   on exactly two values today, `llama_cpp` and `vllm` — not the literal
   string `llama_swap`, and not the literal string `server_agent` either; see
   below for why. LiteLLM is deliberately not on it either, since it forwards
   unrecognized body keys straight to its own upstream (OpenAI/Azure), which
   answer 400 "Unrecognized request argument supplied".

The shape clause (layer 3) is a performance hint, never a correctness gate on
its own — layers 1 and 2 exist precisely because it cannot be one, and it
decides only who is *asked*, never what keeps an incompatible upstream safe.

It cannot be a correctness gate on its own, because an application **type
does not imply the upstream's request schema**. `server_agent` is not an
inference server at all: what actually serves is whatever
`routing.EffectiveRuntimeSpecType` resolves the child's launch spec to (`"" |
vllm | llama_cpp | tgi | ollama | stable_diffusion_cpp | custom`, auto-detected
from the launched binary's basename when the spec leaves `Type` at its
pre-feature default `""`). So the shape clause tests a `server_agent` target against *that*
resolved value (`Target.LiveProgressSpecType`, filled by `targetFrom` at no
extra store cost), never against `Target.Provider` — which for a
`server_agent` mapping is always the literal string `"server_agent"` and says
nothing about the child actually running behind it. `llama_swap` is a proxy,
kept off the shape clause entirely rather than merely excluded from a bigger
list: each model resolves either to a free-text `cmd` (any OpenAI-compatible
server) or to a `peer` at an arbitrary base URL with an injected bearer
token — llama-swap's own configuration example points at OpenRouter — so a
`llama_swap` model can terminate at `api.openai.com`, which is exactly the
case LiteLLM is excluded for; its type says nothing about what actually
answers, so shape alone must never opt it in (a per-mapping `"supported"`
verdict still can, same as any other type).

**The persisted verdict (layers 1–2) comes from parsing the one document that
can actually prove either answer, never from guessing at a value.** A
background pass — the gateway's own context-probe pass
(`cmd/gateway/app_health.go`, riding the SAME response its context-size probe
already fetches, and since issue #58 also reaching a `server_agent`
application's own children through the router's `/upstream/{model}/props`
passthrough below) or the server-agent's own probe of its managed children
(below) — parses a llama.cpp
`/props` response's `default_generation_settings.params` object
(`detectLiveProgressSupport`, `internal/provider/model_info.go`). The key
`timings_per_token` present there means `"supported"`; the `params` object
present but lacking that key means `"unsupported"` — a real verdict about a
real, older llama.cpp build. Only the key's PRESENCE is read; its value is
always `false` (the handler default-constructs the params struct before ever
setting it) and carries no information.

**A model NAME is not part of that evidence.** The verdict is a property of the
server BUILD; a context size is a property of a MODEL. So the gateway's parse
reports the verdict even for a `/props` body carrying no `model`/`model_path` at
all (a nameless `ModelInfo`, `parseModelInfo`) — dropping the whole entry there,
as it once did, discarded a real verdict for a real llama.cpp build. Such a
nameless entry deliberately carries NO context size: an unattributable size must
not be handed to whatever model happened to be probed, so the name matching the
context write needs stays exactly as strict as it was. The per-model
(`{model}`-template) pass attributes the verdict directly, because it GETted
that mapping's own expanded path; the single-probe pass attributes a NAMELESS
verdict to every mapping of the application — one application has one endpoint,
hence one build — while a NAMED one still reaches only the name-matched mapping.

Two shapes are refused as evidence even though they look right. `"role":
"router"` marks llama.cpp's **router-mode** dummy `/props` (issue #55): that
document is the *router's* own compiled schema, not that of the server serving
this model, so it yields `""` in both detector copies regardless of what its
`params` object contains. A wrong `"supported"` from it would be absorbed by the
retry below, but a wrong `"unsupported"` would be permanent and
self-reinforcing — every later probe returns the same dummy, and the no-rewrite
rule then keeps it. And a `default_generation_settings` that is not an object,
or a `params` that is `null`, is not an empty params object: both are `""`, never
`"unsupported"`.

Any other shape — or a fetch that fails outright — leaves the verdict
UNDETERMINED (`""`), and an undetermined verdict must never overwrite an
already-stored one. This is the trap the naive reading ("no key in the
response ⇒ unsupported") would fall into: a vLLM application's own context
probe fetches `/v1/models`, not `/props`, and `timings_per_token` is a
llama.cpp request-schema field vLLM's probe was never asking about. Under
that simplification every vLLM application would be marked `"unsupported"`
and then silently dropped from the live-progress figure by
`wantsLiveProgress` — even though vLLM's own equivalent parameter still
works and the shape clause already sends it the parameters today. So a TGI
`/info` body, an Ollama `/api/show` body, and a vLLM `/v1/models` body all
leave the stored verdict exactly as it was, indistinguishable from a probe
that never got a response at all. That holds for the Ollama document even now
that a probe reads it deliberately (below): `ProbeOllamaVerdicts` returns a
live-progress verdict of `""` on every path, because Ollama exposes no
`timings_per_token`-style surface to have an opinion about.

The verdict is persisted as the mapping's **`live_progress` capability row**
(`model_mapping_capabilities`, migration 78 — see [Data Model
§4](../reference/data-model.md#4-migration-history-135-migrations)), where the
`supported`/`unsupported` vocabulary above is the row's `yes`/`no` and the
undetermined `""` is the **absence of a row**. Both probe write paths
translate through the one function, `routing.LiveProgressCapabilityVerdict`,
rather than each re-spelling the switch, so they cannot disagree about what
"supported" means — and because "undetermined" is now expressed by writing
nothing at all, the no-overwrite rule above needs no writer to remember it.
The row sits deliberately OUTSIDE the `metrics_locked` group that guards every
automated METRIC writer on `model_mappings`. `metrics_locked` lets an operator
pin a NUMBER they are answering for — throughput, context size; a capability is
not that kind of number. Pinning it could only ever produce a WRONG answer,
and unlike a pinned throughput figure a wrong capability has a silent
operational cost: the live figure stays off, with no visible reason, until
someone thinks to unlock the mapping. What an operator gets instead is the
row's own `source` and the precedence rank built on it
([ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped)):
a per-capability guarantee rather than a mapping-wide switch over numbers. No
capability writer restamps `metrics_source`/`metrics_updated_at` either —
writing one must not misattribute this mapping's throughput provenance to a
capability probe. The row's `checked_at` is operator diagnostics and the portal
tooltip only ([API Surface](../reference/api-surface.md#models-servers-applications-mappings));
no decision logic anywhere reads it.

**Two detectors, one rule, deliberately duplicated.** The evidence rule above
is implemented twice — once in the gateway (`internal/provider/model_info.go`),
once in the server-agent module
(`server-agent/internal/collector/probe.go`) — because the two are separate
Go modules sharing no code, the same constraint `memory_probe.go:111`'s
"line-parse is DUPLICATED locally on purpose" comment already documents for
an unrelated feature. Both copies carry a comment pointing at the other, so a
change to one is a deliberate prompt to change the other identically; a
reviewer finding them diverge is a real finding, finding them duplicated is
expected.

The agent's copy exists as the general-purpose path: the agent probes each of
its own children directly over loopback — the mechanics are [Agent-Managed
Model Runtime's per-child probing
section](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time) —
and reports the verdict back on the telemetry channel, where
`writeBackRuntimeCapabilities` (`internal/gateway/agent_ingest.go`) writes it
as the mapping's `live_progress` row — in the SAME row set as that sample's
other capability verdicts, since a row per capability makes them one write
rather than two writers — under the same `runtime_model_probe` capability gate
as the context write-back, and, like every capability writer here,
deliberately **without** a `mapping.MetricsLocked` check: the store's own
`UpsertMappingCapabilities` doc comment is the canonical statement of why.
That probe is `runtime.Status`-based and carries no credential, by design
([Agent-Managed Model Runtime
§10](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time)),
so an api-key-protected child still answers it with a conclusive, cached
`401`/`403` and this write path alone never resolves that child's verdict.

The gateway now has a second path to the same evidence (issue #58):
`GET /upstream/{model}/props`, the router's GET-only, allowlisted passthrough
([Agent-Managed Model Runtime §4.1](agent-runtime-manager.md#41-control-routes)) —
probed only for an agent that declares `runtime_upstream_props`
([§7](agent-runtime-manager.md#7-feature-negotiation)), since an older agent
would 404 `runtime.model_not_managed` on every such request, forever. Unlike
the loopback probe above, this one carries a credential: the gateway's
app-health pass resolves `routing.SpecUpstreamAuth` per mapping and attaches
it — the same per-mapping resolution [Agent-Managed Model Runtime
§3.2](agent-runtime-manager.md#32-placeholders-and-why-no-secret-enters-the-gateway)
describes for ordinary inference — which is how an api-key-protected child's
verdict becomes determinable at all.

**An unchanged verdict at an unchanged rank is never rewritten, on either write path.** Both the
gateway's own context-probe pass and the ingest write-back above hand their
freshly-observed verdicts, together with the mapping's CURRENTLY STORED rows,
to `routing.WritableCapabilityRows` — the one place that answers "which of
these may I write" — and call `UpsertMappingCapabilities` only for what comes
back. A verdict that already agrees, at a source of the same rank, is dropped
there (an agreeing verdict from a HIGHER-ranked writer still lands, because
the rank itself is new information). A capability is stable
by nature — the same upstream build reports the same verdict every single time
it is asked — so without that comparison either pass would drive one
unconditional write per capability per mapping per probe cycle, forever, for a
value that can only change if an operator swaps the upstream binary underneath
the mapping. The same function applies the precedence rank first, which is why
a probe cannot walk over an operator's verdict; the rule and its consequences
are [ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped).

**A second detector rides the identical `/props` fetch: auto-detected
capabilities (#49 sub-project 2)** — the detector, its evidence rule and its
refusals are [ADR-038](../09-architecture-decisions.md#adr-038--capability-detection-one-props-read-three-states-an-open-vocabulary).
`detectCapabilities` (`internal/provider/model_info.go`, byte-for-byte
duplicated in `server-agent/internal/collector/probe.go` under the exact same
"two Go modules, no shared code" precedent as `detectLiveProgressSupport`
above) reads two objects out of the same document, and nothing else:

- `modalities.{vision,video,audio}` — the server's own per-modality input
  support. A key **present** as a bool is the verdict (`true` → `"yes"`,
  `false` → `"no"`); a key **absent** from an otherwise-present `modalities`
  object stays `""` — an older build simply predates it (audio landed
  2025-05-23, video 2026-06-08 upstream), and absence is not a denial. This is
  the same trap the naive "no key ⇒ unsupported" reading falls into above,
  applied to a second field: an older llama.cpp that reports `modalities`
  without `video` at all must never read as "video: no."
- `chat_template_caps.supports_tools` — whether the model's chat template
  *natively* supports tool calls. The whole object is absent on servers older
  than 2026-01-22, which is `""`, never `"no"`.

The identical `"role": "router"` gate applies, for the identical reason: a
llama.cpp router-mode dummy `/props` document yields the zero-value
`Capabilities{}` regardless of what it otherwise contains, rather than a wrong
verdict that the no-rewrite rule would then keep forever.

**Two caveats travel with these verdicts wherever they are shown**, because
both invite a stronger reading than the field actually supports:

- `modalities.video: true` means the **binary was built with video support
  AND the model has a vision encoder** (upstream's
  `mtmd_helper_support_video` returns `mtmd_support_vision` under `#ifdef
  MTMD_VIDEO`) — a build-plus-vision fact, not "this model understands
  video."
- `chat_template_caps.supports_tools: false` means the model has **no native
  tool-call template**, not that tool calls fail: with `--jinja` (llama.cpp's
  default since 2025-11-27) tools are accepted for every model through a
  generic handler, so `"no"` here means degraded prompt quality, never a
  rejected request.

**One fetch answers every verdict this document can yield.**
`ProbePropsVerdicts` (`server-agent/internal/collector/probe.go`, replacing
the narrower, single-verdict `ProbeLiveProgressSupport`) GETs `/props` exactly
once per cache miss and hands the identical bytes to both detectors, returning
`PropsVerdicts{LiveProgress, Caps}` together — the whole point being that a
`llama_cpp` child that used to be asked once per verdict kind is now asked
once, period, regardless of how many verdicts the one document yields. The
agent's own probe (`probeRuntimeChildProps`, [Agent-Managed Model Runtime
§10](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time))
caches that whole pair keyed by `(SpecID, PID, Type, Model)` — once per
process generation, like the context cache beside it. The model has been in
the key since #54, because one `ollama serve` process serves many models and
a spec repointed at another one keeps its PID. The type has been in it since
#154, because a type edit, too, is applied to a running child with the same
PID, and the type decides which document is read.

**A third document, read by a detector that can only ever answer `yes`:
Ollama's `POST /api/show` (issue #54).** `detectOllamaCapabilities`
(`server-agent/internal/collector/probe.go`) is a **sibling** of
`detectCapabilities`, not a branch inside it — `/props` and `/api/show` share
no field, so a single function over both would be two detectors sharing a
name and a signature. It reads exactly one thing — the response's
`capabilities` array — maps `vision`, `tools` and `audio` onto the structured
fields, and carries every other name into `Extra` (trimmed and lower-cased,
so `" Vision "` still matches the structured field and a publisher's
`" Weather.V2 "` arrives as `weather.v2`). Unlike the two detectors above it exists in the **agent module
only**, because only the agent probes `/api/show`: shipping an uncalled copy
in the gateway would be dead code. It becomes a twin, under the same drift
discipline, the day the gateway gains its own Ollama probe.

**Its evidence rule is asymmetric with the `/props` rule, and deliberately
so: this detector can never produce a `no`.** Ollama's capability array is
**not exhaustive** — absence means *unknown*, never *denied* — and five
independent facts in upstream's own Go source say so:

1. `Capabilities()` logs `slog.Warn("unknown capabilities for model")` when
   detection yields an empty result. Upstream's own word for it is *unknown*.
2. The JSON field is `omitempty`, so a model it cannot determine emits no key
   at all — byte-identical to a pre-v0.7.0 server that has no such field.
3. `ggufCapabilities` returns early with none when the model file cannot be
   opened (`slog.Error("couldn't open model file")`). A transient read
   failure silently shortens the list and nothing marks the response
   degraded.
4. Detection is **substring heuristics over the chat template**: a
   tool-capable model whose template lacks the literal `tools`/`tool_call`
   reports no tools. Non-GGUF and remote models get capabilities only from
   the manifest array.
5. `filterUnsupportedCapabilities` deliberately strips real vision/audio for
   some builds — the omission then describes the runner, not the model.

So every verdict this detector writes is `"yes"`, and the rows it produces
are only ever `yes` rows. Deriving a `no` from a missing name would encode
read failures, template heuristics and runner quirks as operator-visible
denials — permanent ones, since the no-rewrite rule would then keep them.

Two names get specific treatment, both for the same reason (a name must carry
evidence to become a row):

- **`completion` is dropped**, not filed under `Extra` as unknown noise:
  upstream *assumes* it whenever a model has no `pooling_type` rather than
  detecting it, so its presence or absence asserts nothing.
- **`image` is NOT vision and is never folded into it.** In Ollama's model
  this name is image *generation* — it was introduced as
  `CapabilityImageGeneration`, its error string reads "image generation", and
  the only code path that ever required it guards
  `/v1/images/generations`. It reaches `Extra` like any other unmapped name,
  where an operator sees the name Ollama actually used. Upstream's own test
  calls the pair `["image","vision"]` "image editing", which is exactly why
  reading one as the other would be wrong rather than merely imprecise.

Everything else — `insert`, `thinking`, `embedding`, `image`, and any string
a cloud publisher wrote into its manifest — is a real assertion and is kept
verbatim, which is what the open vocabulary exists for rather than an
exception to it.

**The open vocabulary is BOUNDED, because `/api/show` is the first document
in this system that puts third-party strings of unbounded count and length
onto the telemetry wire.** The detector clamps both: at most **64** names
reach `Extra`, and a name longer than **128 bytes** is dropped. Neither
number is a taste judgement — each is read off a ceiling this system
actually has.

- **The count answers the FRAME.** Every carried name becomes one wire entry
  inside the single agent↔gateway WebSocket frame, whose cap is 1 MiB
  (`gwapi.MaxWSFrameBytes` / the gateway's `maxAgentFrameBytes`), and a frame
  one byte over it fails the read and closes 1009 — taking down the one
  connection telemetry, the system and runtime reports, the
  `runtime_config` push and the certificate doorbell all share. Nothing on
  the write path sizes a telemetry frame against that cap. Measured before
  the bound existed: a 965,058-byte `/api/show` body — valid JSON, and under
  the probe's own 1 MiB read cap — declared 107,615 names and produced a
  3,655,456-byte `capabilities` object, 3.5× the frame cap; and since a
  stable verdict set is cached for the whole pid generation, every later
  cycle would have rebuilt the same oversized frame.

  **What the bound closes, and what it leaves.** The **per-child** cost is
  bounded: at most ~10 KiB (`64 × (34 + 128)` = 10,368 bytes), and it no
  longer follows what a third-party model manifest declares. The
  **fleet-wide** total is not bounded — it is the *product*, children ×
  per-child cost — so what it now scales with is the number of children an
  operator configured. Measured on real frames: 64 worst-case children →
  668,033 bytes, 100 → 1,043,621, and **101 worst-case Ollama children still
  overflow the 1 MiB frame**, against ~75 KiB for 256 children carrying no
  capabilities object at all (and `maxRuntimeSamplesPerSample` = 256 shows
  the ingest does contemplate that many runtime entries). That residual takes
  far harder input than the defect the bound closes — 101+ concurrently
  running Ollama children, each with a padded manifest, versus a single model
  pull — and closing it is not a name bound at all: it needs the agent's
  write path to size a telemetry frame against the cap, which nothing on that
  path does today. Recorded as pre-existing, with its own change to make.
- **The length answers the INDEX.** A capability name is half of
  `model_mapping_capabilities`' primary key `(mapping_id, capability)`, a
  PostgreSQL btree index tuple may not exceed 2704 bytes, and
  `UpsertMappingCapabilities` is atomic — so ONE over-long name would fail
  the whole statement and drop **every** capability row for that mapping.

The pair `64`/`128 bytes` is the same pair the runtime-log subscribe path
already uses against the same frame ceiling
([Agent-Managed Model Runtime
§14.5](agent-runtime-manager.md#145-overflow-is-always-visible)),
which **rejects** where this one **clamps** — the difference being what the
caller can express: a rejected subscription hands back a window guaranteed
to stay empty, while a dropped capability simply leaves a row absent, and an
absent row is what this model already means by "unknown". One further
difference is worth naming rather than glossing: that precedent is a
*complete* bound, and its own comment can therefore do the product ("~8 KiB
at the ceiling"), because the number of watched specs is bounded per server
too. This pair's multiplier — the child count — is not bounded anywhere, per
the product above. Three properties
make the clamp safe rather than merely bounded. It stops **appending** but
keeps **scanning**, so a hostile tail of publisher strings can never
displace `vision`/`tools`/`audio`. An over-long name is **dropped, never
truncated**: a truncated name is a *different* capability, and it would be
stored as a confident `yes` under a name nothing upstream ever declared. And
every drop is reported **once, at `Warn`, with its count** — the agent's own
default level is info, and a clamp is otherwise silent by construction,
since a dropped verdict shows up only as a missing row.

**The INPUT is bounded too, not just the output.** A *complete* body over
**256 KiB** — a quarter of that same 1 MiB ceiling, and roughly fifty times
the largest real answer, since this probe sends no `verbose` flag and gets
the compact form — is reported as **no verdicts at all**, so every capability
stays unknown instead of being answered out of whichever 64 names the clamp
happened to keep. That refusal is *conclusive*, which is the existing rule
applied rather than a new one ("any other well-formed body that simply is not
that document" has always been conclusive here): it therefore costs one read
and one `Warn` per pid generation instead of re-reading a quarter-megabyte
document every collect cycle for the child's whole life, invisibly, since the
caller logs only a Debug retry. A body that is *not* complete keeps its own
answer — the truncated-JSON check runs first and still says "ask again".

**One more document, with a twin from the start: `sd-server`'s
`GET /sdcpp/v1/capabilities` (issue #154).** The agent's
`parseSdcppCapabilities` (`server-agent/internal/collector/sdcpp.go`, called
by `ProbeSdcppVerdicts`) and the gateway's `parseSdcppCapabilities`
(`internal/provider/sdcpp_capabilities.go`, which reads an external
application's copy of the same document) are a deliberate duplicate under the
drift discipline above. Each doc comment names the other copy. The
`sdcppImageCases` table, duplicated verbatim in both modules' tests, pins both
parsers to one rule: `img_gen` in the exhaustive `supported_modes` list is
`yes`, a list without it is `no`, and an absent or null list is no verdict.
The `/props` twins' shared tables are kept identical by hand. These two are
also compared mechanically: the gateway's
`TestSdcppImageCasesMatchTheAgentsTable` reads the agent's test file and
fails when the two declarations differ by a byte, or when either is missing.
A change to one parser and its own table therefore cannot pass both suites.

**A second twin reads the same document for the image options.** The agent's
`parseSdcppImageOptions` (`server-agent/internal/collector/sdcpp_image_options.go`)
and the gateway's (`internal/provider/sdcpp_image_options.go`, which reads an
external application's copy of the document) are the same kind of deliberate
duplicate, each doc comment naming the other. Unlike `parseSdcppCapabilities`
this one is **lenient**: it reads what it can and leaves everything else at
zero (*unknown*), so a malformed options block can never suppress or alter the
`image` verdict above. The `sdcppImageOptionsCases` table, duplicated verbatim
in both modules' tests, pins both copies, and the gateway's
`TestSdcppImageOptionsCasesMatchTheAgentsTable` reads the agent's test file and
fails when the two declarations differ by a byte, or when either is missing.
The result rides the sample as `runtimes[].image_options` (§8.3.2); the
gateway only mirrors it into the volatile runtime-status registry for the
portal composer ([API Compatibility & Inference
§3.4](compatibility-and-inference.md#34-openai-images-generations)).

**A third twin, for a different document: audio.cpp's `GET /v1/models` (issue #255).**
The agent's `parseAudioCppModels` (`server-agent/internal/collector/audiocpp.go`, called
by `ProbeAudioCppVerdicts`) and the gateway's (`internal/provider/audiocpp_models.go`,
which reads a static `audio_cpp` application's copy of the same listing) are the same
kind of deliberate duplicate, each doc comment naming the other. Both read the one entry
whose `id` is the model and decide **both** verdicts from its `task`: `tts` or `clon`
is `(speech, yes)` with `(transcription, no)`, `asr` the reverse, any other non-empty
task `no` for both, and an absent task, an unlisted model or an unreadable body no
verdict; the task match ignores case and surrounding whitespace, and `loaded` is
deliberately never decoded (whether a model is resident is the health axis, not the
capability axis). The `audioCppModelCases` table, duplicated verbatim in both modules'
tests, pins both copies, and the gateway's `TestAudioCppModelsCasesMatchTheAgentsTable`
reads the agent's test file and fails when the two declarations differ by a byte, or when
either is missing, so a change to one parser and its own table cannot pass both suites. The
same entry's `mode` also states the `transcription_streaming` verdict (an `asr` model) and the
`speech_streaming` verdict (a `tts` or `clon` model, agent 0.11.1, [ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)),
decided by both copies under the same table.
The result rides the sample as `runtimes[].capabilities` under the source
`audiocpp_models`, and the agent sends it only while the gateway declares
`capability_source_audiocpp` ([Agent-Managed Model Runtime
§3.4](agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation)).

**The probe NAMES itself, and its name ranks with the other probes.** The
agent reports `capabilities.source` on the wire — `llama_cpp_props`,
`ollama_api_show`, since issue #154 `sdcpp_capabilities` and since issue #255
`audiocpp_models`
(`routing.CapabilitySourceOllamaAPIShow`/`routing.CapabilitySourceSdcppCapabilities`/`routing.CapabilitySourceAudioCppModels`)
— and the gateway stamps its rows with what was reported instead of
re-deriving the provenance from the spec type it pushed itself. The sample
carries a `spec_id` but no runtime type, so the gateway cannot tell the
four documents apart on its own; two alternatives were refused, and for the
same reason. Guessing the probe from row CONTENT (Ollama never reports a
`no` and never a live-progress verdict; `sdcpp_capabilities` never reports
anything but `image`; `audiocpp_models` never anything but `speech` and
`transcription`) is a heuristic that an all-`yes` `/props` document
defeats, and re-deriving `routing.EffectiveRuntimeSpecType` from the spec the
ingest already loads would trade the reporter's report for an inference from
configuration, duplicating the agent's branch condition in a second module
where the two can drift. `ollama_api_show`, `sdcpp_capabilities` and
`audiocpp_models` all rank **1** through `capabilitySourceRank`'s default branch,
with no case of their own and no rank-table edit: none can ever overwrite `manual`
(3) or `vision_benchmark` (2), and each repairs its own drift at 1 against 1.

**The gateway's allowlist of claimable sources is a trust boundary, not a
typo filter.** `rowSource` (`internal/gateway/agent_ingest.go`) accepts
exactly the four PROBE names an agent runs, plus an absent/empty field for
an agent that predates the field (which keeps the historical
`llama_cpp_props` default — safe rather than merely convenient, since such an
agent probes `/props`, and an Ollama child answers that with a `404`, hence
no verdicts and no rows). Anything else **voids the whole pass**,
live-progress row included: an agent claiming `manual` or `vision_benchmark`
writes nothing at all. Clamping an unrecognised name onto the default was
rejected as worse than dropping — it would print a provenance nobody reported
on the one column whose job is to say who said this — and dropping is the
option that stays safe against the rank, since an unrecognised source ranks 1
and a blind write would let unknown provenance overwrite a real probe at
equal rank. The drop is logged at **`Warn`**, not `Debug`: the gateway's
default level is `info`, so at
`Debug` a newer agent reporting a fifth source would lose every capability
row it ever sent with nothing anywhere to say why, and the rows' absence
reads as plain "unknown".

**Three combinations are refused outright rather than attributed: a
live-progress verdict sourced `ollama_api_show`, `sdcpp_capabilities` or
`audiocpp_models` (the last since issue #255).**
Such a sample writes no `live_progress` row at all. None of Ollama, `sd-server`
and audio.cpp exposes a `timings_per_token`-style surface, so none of those
documents can carry evidence about live progress in *either* direction, and a
row attributed to any of those probes would be a false provenance whatever verdict
it held — which is exactly the claim `routing.CapabilityRow`'s own source
documentation makes. No honest agent sends any of the three combinations
(`ProbeOllamaVerdicts`, `ProbeSdcppVerdicts` and `ProbeAudioCppVerdicts` all
leave the field `""` on every return path), and that is *why* the ingest
enforces it rather than documenting it: an invariant a caller can violate is not
an invariant. The rest of the pass still lands in every case — a `vision`/`tools`
verdict is something `/api/show` really can answer, the `image` verdict is what
`/sdcpp/v1/capabilities` answers, and the `speech` and `transcription` verdicts
are what the audio.cpp listing answers — and each dropped row is logged at
`Warn`. One consequence follows: a `live_progress` row can now only ever carry
`llama_cpp_props`.

**A fourth combination is refused for the same reason, generalised: any
`sdcpp_capabilities` row that is not `image`.** `/sdcpp/v1/capabilities`
answers exactly one question — whether the loaded model's `supported_modes`
list holds `img_gen` — so a row under this source for `vision`, `tools`, or
any other name is a claim the document never made, in either verdict
direction (`no` is writable for `image` here, unlike under
`ollama_api_show`, because `supported_modes` is exhaustive). Dropped at
`Warn`, same as the three above; the `image` verdict itself still rides the
pass.

**A fifth is refused on the same argument with a two-name allowlist: any
`audiocpp_models` row that is not `speech` or `transcription` (issue #255).**
audio.cpp's `/v1/models` listing states each model's one `task`, from which
exactly two questions are answered, so a row under this source for `vision`,
`tools` or any other name is a claim the listing never made. Both names stay
writable in **both** directions, unlike the single `image` name above, because
the listing's task is authoritative: a `tts` model is `(speech, yes)` with
`(transcription, no)`, an `asr` model the reverse. Dropped at `Warn`; the
`speech` and `transcription` verdicts still ride the pass.

**Four names are RESERVED and may not arrive from a probe at all: `mtp`,
`live_progress`, `speculation_observed` and `image_edit`.** The criterion is that
this codebase *reasons about* all four and no detector can *observe* any of them,
so a probe reporting one is reporting a publisher's string or a bug, never
evidence. `mtp` is detected nowhere today — the row comes from the portal's
operator checkbox (`manual`) or its model-name heuristic (`legacy`) — and it
feeds nothing at all any more: the router's flat +30 MTP bonus that once read
it through `MappingCandidate.IsMTP` is deleted, and the candidate carries no
`mtp` verdict to read ([ADR-040](../09-architecture-decisions.md#adr-040--the-flat-mtp-bonus-is-deleted-mtp-splits-into-a-declared-trait-and-an-observed-one)).
What a probe's `yes` would still do is overwrite that DISPLAY for every
mapping neither the operator nor the heuristic ever touched, presenting an
unvetted manifest string as an attested capability. `live_progress` has a
dedicated wire field of its own, and for an Ollama child that field is always
`""`, so a manifest string would not merely collide with the dedicated answer,
it would *be* the answer, and the router would then send `timings_per_token`
to an upstream that does not understand it. Those two were unreachable before
this detector existed, because nothing produced the open `Extra` list at all.
`speculation_observed` is the third, and it is the one where a probe's verdict
would be **permanent**. Neither `/props` nor `/api/show` says anything about
speculative decoding, so no honest agent has anything to report here in either
direction; a `no` is a verdict the capability itself says cannot exist; and it
would arrive at rank 1, which TIES the gateway's own `llama_cpp_timings` row —
writable by design. What makes a tie safe for the *cadence-driven* rank-1
writers is that the losing writer repairs its row on the next tick, and that
repair is exactly what this one does not have: the gateway writes the row at
most once per mapping per PROCESS lifetime, so it never rewrites what it
wrote, and a false verdict would stand until a restart. The criterion above
("reasons about it, cannot observe it") is met here by the gateway's own
observation rather than by a detector's silence.

`image_edit` is the fourth, and it is **derived**, not observed by anyone:
whether a model may be edited is `image: yes` and no operator `image_edit: no`
row, read at the gate (`routing.ImpliedImageEdit`, [Routing & Model Selection
§2.3](routing-and-model-selection.md#23-the-capability-gate)), because
`sd-server` publishes no per-model edit signal. The only row the name ever
carries is the operator's opt-out, written from the mapping form at `manual`
rank, so there is no legitimate agent writer in either direction — the reverse of
`image`, which this list deliberately leaves **off** because the `sd-server`
probe really does write it. The harm is the `no`: an agent's rank-1
`image_edit: no` on a mapping that generates would silently disable edit for it,
and when the operator reset the opt-out (a deleted row is how *unknown* is stored)
the next sample would write it back; a `yes` is inert to the gate but would show
the operator an unvetted row as an attested capability
([ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)).

**Write-once-at-rank-1 is what `mtp` and `speculation_observed` share, not
what distinguishes them — do not restore an older wording that called it
unique to the observed one.** `mtp`'s rank-1 `legacy` row is written only for
a brand-new mapping, at both creation sites, and nothing re-derives it
afterwards
([§11.1](../11-risks-and-technical-debt.md#111-operational-risks) records
that nothing re-probes `mtp` on an existing mapping at all), so a tie-ranked
write from an agent's open list would never be repaired there either. That
shared shape is why both names are reserved. What differs is the repair left
over, and it runs the other way: `mtp` has an operator control on the mapping
form whose rank-3 `manual` row outranks every automated writer permanently —
and it needs to, because nothing re-derives `mtp` even across a restart —
while `speculation_observed` has no control on that form at all (it submits
`mtp` and `vision` only) and is repaired only by the process itself, the next
speculating completion after a restart overwriting a false `no` at rank 1
against rank 1. `vision`/`video`/`audio`/`tools` are deliberately **not**
reserved: those four are exactly what the llama.cpp and Ollama detectors
read out of their documents (the sd-server probe reads `image` alone).

The rule is enforced at the **ingest**, because that is the boundary in the
path of a buggy or hostile agent putting the name straight into its verdict
list; the agent's own detector skips the **first two** as well, but that
filter only ever meets a publisher's string, and it carries no entry for
`speculation_observed` because that name appears in none of the three
documents the agent's detectors read. The drop is logged at `Warn` and the
rest of the pass still lands. The day a real MTP detector exists it reports through a field
this codebase defined — the way live-progress support does — or the reserved
list changes on both sides; what it must not do is arrive on the open list,
whose whole purpose is carrying strings nobody here has vetted.

**What this does NOT cover, and why each is its own change.** A *directly
configured* Ollama application (no agent) still gets no capability
detection: detection is agent-side, over loopback, and the gateway's own
app-health probe issues `GET`s. Closing it needs a POST-capable
`fetchModelInfo` **and** a fan-out decision, because one Ollama endpoint
serves many models — a complete answer is one `/api/show` per mapping per
probe cycle, not one per application. `GET /api/tags`, which would cover a
whole server in one request, was rejected as the source: it needs Ollama
v0.30.0 and under-reports `tools`/`thinking` for models whose template lives
only in the GGUF. `/api/ps` is not read for the context size — its
`context_length` is the loaded runner's effective `num_ctx` (and `0` when
nothing is loaded), a different quantity from `/api/show`'s model maximum
([Agent-Managed Model Runtime
§3.4](agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation)).
And the agent router's `GET`-only `/upstream/{model}/props` allowlist was
**not** widened: it is a security boundary, and the loopback probe reaches an
Ollama child without it.

**Persistence is one row per capability, with a provenance rank where the
columns had a lock.** Every verdict a capability probe yields — off
llama.cpp's `/props`, Ollama's `/api/show`, stable-diffusion.cpp's
`/sdcpp/v1/capabilities` or audio.cpp's `/v1/models` — is a
`model_mapping_capabilities` row keyed by `(mapping_id, capability)`
(migration 78; migration 79 then dropped the eleven `model_mappings` columns
that used to hold these verdicts — [Data Model
§4](../reference/data-model.md#4-migration-history-135-migrations)). The four
names the `/props` detector reads are `vision`/`video`/`audio`/`tools`; every
OTHER capability name an agent reports on the wire becomes its own row too,
carried verbatim even when this codebase has never heard of it, so the open
upstream vocabulary needs no `cap_extra` array beside four real columns any
more. A verdict of `""` produces **no row at
all**, and the absence of a row is what UNKNOWN means — which is why a partial
answer (an older llama.cpp reporting `modalities` but no
`chat_template_caps`) cannot clear a `tools` verdict a previous probe
established: there is no empty verdict for it to write. There are **four
probe write paths**, each stamping the row's `source` with the probe that
produced the document plus the observation time as `checked_at`, and naming
them individually is the point — a rule about capability provenance has to be
placed on all four, or on the ones that carry the risk, and that is a decision
nobody can make from a count:

- **The gateway's own `/props` pass** (`cmd/gateway/app_health.go`). The
  app-health loop reads capability evidence off the *same* `ProbeModelInfo`
  response it takes the context size from — `PickModelCapabilities` and
  `PickModelLiveProgressSupport` on the `{model}` per-model branch,
  `info.Caps`/`info.LiveProgressSupport` directly on the single-probe branch
  — and hands both to `applyCapabilityWrite`, which goes
  `probedCapabilityRows` → `writeCapabilityRows` →
  `routing.WritableCapabilityRows` →
  `routing.MappingStore.UpsertMappingCapabilities`. `probedCapabilityRows`
  **hard-codes** `source = llama_cpp_props`: this path can stamp nothing
  else, because the only document it reads is llama.cpp's `/props`.
- **The gateway's own stable-diffusion.cpp pass** (`probeSdcppCapabilities`,
  same file), for each active **external** `stable_diffusion_cpp`
  application: `GET /sdcpp/v1/capabilities`, projected by
  `sdcppCapabilityRows` into at most one `image` row with
  `source = sdcpp_capabilities` — a real `no` when the exhaustive
  `supported_modes` list lacks `img_gen` — and written through the same
  `writeCapabilityRows`, so every guard below applies unchanged. Attribution
  and the rest of its rules are in [Routing & Model Selection
  §2.3](routing-and-model-selection.md#23-the-capability-gate).
- **The gateway's own audio.cpp pass** (`probeAudioCppModels`, same file), for each
  active application of type `audio_cpp` (a static, operator-run server): one
  `GET /v1/models` **per active mapping** (the verdict is per model, so unlike the
  sd-server pass it is not one probe per application), projected by
  `audioCppCapabilityRows` into at most **two** rows, `speech` and `transcription`, each
  with `source = audiocpp_models` and each only when stated. The listing's per-model
  `task` decides both at once: `tts`/`clon` is `(speech, yes)` and `(transcription,
  no)`, `asr` is `(transcription, yes)` and `(speech, no)`, any other non-empty task is
  `no` for both, and a model the listing does not name (it was taken to list **loaded**
  models only; a v0.9.1 probe also saw an unloaded model named, and the verdicts read
  `task`, never `loaded`: the prober does decode `loaded` too since issue #251, but it
  gates only the pass's separate, post-verdict voices step, which caches a loaded speech
  model's voices (a clone model's configured presets included, ADR-075), [ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter), never a verdict), an entry with no task, an unreachable server
  or an unreadable body writes **no row**, because none of those states that the
  model cannot speak or transcribe. It is written through the same `writeCapabilityRows`, so every
  guard below applies unchanged. The pass reaches a **static** application only: it does
  not probe a `server_agent` application at all, because the agent router's `/v1/models`
  carries no `task`, and an agent-launched `audio_cpp` child's verdicts come from the
  agent's own read of the child's listing, reported under the same source through the
  ingest below ([Routing & Model Selection
  §2.3](routing-and-model-selection.md#23-the-capability-gate),
  [ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only),
  [ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)).
- **The agent's telemetry ingest**
  (`internal/gateway/agent_ingest.go`, `writeBackRuntimeCapabilities` →
  `runtimeSampleCapabilityRows`). It stamps whichever of
  `llama_cpp_props`/`ollama_api_show`/`sdcpp_capabilities`/`audiocpp_models` the agent
  **reported** (above), because the agent probes four kinds of child and
  only its report says which document a verdict came off. The third is
  accepted for the `image` row only and the fourth for the `speech` and
  `transcription` rows only (`rowSource`,
  `runtimeSampleCapabilityRows`, with no feature check). What the agent
  features `capability_source_sdcpp` and `capability_source_audiocpp` gate is the
  AGENT's sending: the agent reports a source only while this gateway declares its
  name, as the agent last read it (up to about 30 s old). The third is
  an **agent-launched** `stable_diffusion_cpp` child's own read of the
  identical document the sd-server bullet above reads externally (issue #154), and the
  fourth is an **agent-launched** `audio_cpp` child's own read of the `/v1/models`
  listing the audio.cpp bullet above reads from a static application (issue #255,
  [Routing & Model Selection
  §2.3](routing-and-model-selection.md#23-the-capability-gate)).

The `/props` pass and the ingest both translate a live-progress verdict
through the one `routing.LiveProgressCapabilityVerdict`, and all four ask the
one `routing.WritableCapabilityRows` — which is how they cannot drift apart on
the rules they share (`agent_ingest.go` names its sibling explicitly, and so
does `probedCapabilityRows`).

Their *differences* are what a rule has to be placed against. The
reserved-name refusal — `mtp`, `live_progress`, `speculation_observed` and
`image_edit` may not arrive from a probe — lives on the **agent-ingest path only** among the
PROBE writers, deliberately: that is the boundary where an agent's bytes
arrive, and it is the only probe path with an open vocabulary to police.

A **second** reservation, with a different motivation and a deliberately
different shape, guards the OPERATOR's own write
(`portal.reservedManualVerdicts`). There the danger is not untrusted bytes but an
entirely reasonable-looking admin request: a `manual` row is rank 3 and nothing
re-derives it, so a manual `live_progress: "no"` reaches
`Target.LiveProgressSupport` as `"unsupported"` and permanently, silently vetoes
the operator's own live-timings switch — the switch's own condition 5 — on an
endpoint they were not thinking about, with no probe able to outrank it and no
control on the mapping form able to clear it (that form submits `mtp` and
`vision` only). `speculation_observed` is reserved in both directions on the
structural half of the same argument: its one writer is the gateway's observation
of relayed traffic, at rank 1 and at most once per mapping per process lifetime,
so a manual row survives even a restart, and a `"no"` states something its
vocabulary cannot mean. `image_edit` is on the probe list above and **not** on this
one: `image_edit: "no"` is the operator's own opt-out
([ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)),
while `(image, no)`, by contrast, is reserved here, and `(speech, no)` and
`(transcription, no)` with it, for the same reason: the audio.cpp read (the gateway's pass or the agent's) is the writer
entitled to establish it, and a rank-3 manual `no` would outrank that probe forever. **`mtp` is on neither list**, because it is the one
internal name that HAS an operator control, whose rank-3 permanence is exactly
how that control is meant to work.

The portal refusal is keyed on the **(name, verdict) pair**, not on the name,
and it never refuses the RESET. Both narrowings are load-bearing.

`live_progress: "yes"` stays **allowed**, because this row has two consumers that
read it with OPPOSITE semantics and only one of them is what #81 was about. The
Responses gate's condition 5 is a veto, so a positive verdict permits nothing
there; but `internal/provider`'s `wantsLiveProgress` decides on it in BOTH
directions — `"supported"` returns true *ahead of* its shape clause, which covers
only `llama_cpp` and `vllm`. The detectors are **document-keyed, not
type-keyed**: a probe establishes this row for anything that answers the
configured probe path with a llama.cpp `/props` document, which includes a
`server_agent` child whose resolved type is `custom` but whose binary is
llama-server — `collector.LiveProgressProbePath` is deliberately not type-derived
for exactly that reason — and a proxy an operator pointed at `/props`. So the
population with no probe answer at all is narrower than the kind list: a tolerant
upstream serving no such document (`tgi`, a `litellm` forwarding elsewhere), or
any mapping with no probe path configured. For those a manual `"yes"` is the only
opt-in that ever existed; and where a probe DOES answer, `manual` is rank 3
against its rank 1, so allowing `"yes"` is also the operator's override of a
detector they distrust. A name-keyed refusal removed both to prevent nothing.

The RESET (`""`) is never refused either, because a row minted before the
reservation existed would otherwise be permanently uncorrectable — the objection
`normalizeCapabilityVerdicts`' own doc comment raises against name-whitelisting,
and the reason [§11.1](../11-risks-and-technical-debt.md#111-operational-risks)
can keep recording "a manual verdict has no way back" as closed.

**What the refusal costs, stated because nothing else records it — and it is one
configuration, not a class.** A manual `"no"` only ever bought something where
something else would otherwise SEND the parameters, and on the translate path
that is `wantsLiveProgress`'s shape clause, which holds `llama_cpp` and `vllm`
alone. Four of the five cases therefore lose nothing:

| upstream | did a manual `"no"` buy anything? |
|---|---|
| off the shape clause (`llama_swap`, `litellm`, `tgi`, `ollama`, `stable_diffusion_cpp`, `custom`) | **no** — no row already means "do not send" |
| `vllm` | **no** — it tolerates both parameters, so it has nothing to refuse |
| `llama_cpp` that refuses, **with** a probe path | **no** — the `/props` detector writes `"unsupported"` itself, at rank 1 |
| `llama_cpp` that refuses, **without** a probe path (the portal default) | **yes** — the only durable opt-out |

Only the last row pays. There a manual `"no"` was the single way to stop one
wasted round trip per mapping per memo TTL, because neither rejection path
persists anything — `CompleteStream`'s retry and `proxyNative` both write only the
in-process memo — so the cost recurs every TTL and after every restart, and
`/v1/chat/completions` has no `responses_live_timings_enabled` switch of its own
to fall back on. What that operator gains instead is a **better** remedy than the
pin: configuring the probe path lets the detector answer authoritatively at rank
1, and unlike a manual row it is re-derived when the build changes. The trade is
deliberate on that basis — a silent, permanent, CROSS-ENDPOINT veto on a control
the operator explicitly switched on is worse than a bounded, self-healing round
trip on one configuration that has its own fix. `/v1/responses` keeps the switch
itself.

`speculation_observed` is refused in both directions because it costs nothing:
nothing routes, scores or filters on it, so no control is taken away.

The two lists are separate copies by construction, not by oversight:
`internal/portal` may not import `internal/gateway` (a frozen forbidden edge), so
both are keyed on the same `routing.Capability*` constants instead — and they are
keyed differently on purpose, a NAME at the ingest boundary where the threat is
untrusted bytes, a PAIR at the portal where it is a reasonable-looking request. The gateway path's
`caps.Extra` is empty by construction (its `detectCapabilities` writes only
the four structured fields), so no unvetted name can reach
`probedCapabilityRows` today. The day the gateway grows a detector that fills
`Extra`, that path needs the same filter, and the reserved list has to become
reachable from `cmd/gateway`.

**Four more writers exist, and none of them is a probe**: the operator's own
form (`manual`), the portal's model-name MTP heuristic at *both*
mapping-creation sites (`legacy`), the vision benchmark (`vision_benchmark`),
and the request path itself (`llama_cpp_timings`, the observation below). So
`model_mapping_capabilities` has **six production writers, two of them
probes**, counted the way
[ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped)
counts them — one per writer that has a rule of its own, which is *five*
`UpsertMappingCapabilities` call sites, because the operator's form and the
heuristic share the portal's single helper. None of the six consults
`metrics_locked` or touches `metrics_source`/`metrics_updated_at`.

**One verdict is OBSERVED off relayed traffic rather than fetched from a
document: `speculation_observed`.** Neither `/props` nor `/api/show` says
whether the endpoint behind a mapping is actually running speculative
decoding, but a completion the gateway has just relayed does: llama.cpp
attaches `timings.draft_n` — the number of tokens a draft model proposed for
that turn — to the non-streaming chat body, to the final frame of a
chat-completions stream (the same chunk as the terminal `usage`), and to the
terminal frame of a Responses-API stream. **Those three are the whole list of
shapes that carry a `timings` object with `timings_per_token` unset — unset by the
client AND not injected by the operator's Responses live-timings opt-in** — measured
for the Responses stream: with the flag unset, exactly ONE frame of a 48-frame
request carried `timings`, the terminal one (§8.4.3's measurement). The flag
adds one to a chat stream's PARTIAL chunks, which is where the translate path's
own mid-stream rate comes from (`openai_compatible.go`'s `CompleteStream`; the
`upstream` bullet above), and — measured on the same deployment — to a
**Responses** stream's partials as well, 39 of those 48 frames; `draft_n` itself
still arrives on the terminal frame with the flag set, so nothing below changes
either way. **The Responses pair must be kept apart:** the *stream's* terminal `response.completed` frame carries
`timings`, while the **non-streaming** `/v1/responses` body carries no
`timings` object at all — as no Anthropic shape and no ASR response does
either, so `DraftTokens` stays 0 on all of them whatever the upstream is
actually doing. The code has exactly three read sites for the counter, one per
shape on that list and none on a non-streaming Responses body: two in
`provider/openai_compatible.go` (the chat body and the chat stream's chunks)
and `mergeResponsesUsage`
(`internal/gateway/native_passthrough.go`, the Responses stream's frames).
`inference.Usage.DraftTokens` carries it, and `recordUsage`
(`internal/gateway/inference_complete.go`) records one
`speculation_observed` row, verdict `yes`, source `llama_cpp_timings`, when
it is `> 0`. Four properties are the design:

- **Information only.** Nothing routes, scores or filters on it — the scorer
  never sees a capability verdict at all — and it is not `mtp`, which is a
  claim about the model's architecture rather than about what this deployment
  has been seen doing
  ([ADR-040](../09-architecture-decisions.md#adr-040--the-flat-mtp-bonus-is-deleted-mtp-splits-into-a-declared-trait-and-an-observed-one)).
- **Positive-only, structurally.** llama.cpp emits the counter only under
  `if (n_draft_tokens > 0)`, so with speculation off the key is **absent, not
  zero**; there is no wire state meaning "confirmed not speculating", so no
  code path writes a `no`, and the absence of a chip is equally what a cache
  hit, a short completion, a stream without its usage chunk, an error, a
  non-llama.cpp upstream, or a model nobody has routed a request to yet all
  produce. The portal's tooltip says so in both languages.
- **Ranked 1 through `capabilitySourceRank`'s default branch**, with no case
  of its own and no rank-table edit — the `ollama_api_show` precedent: it can
  never overwrite `manual` (3) or `vision_benchmark` (2), and it repairs its
  own drift at 1 against 1. The writer reads the stored rows and asks
  `routing.WritableCapabilityRows` like every other writer here, so a failed
  read writes nothing rather than writing blind — and unlike its siblings it
  logs a `Debug` line when the row is dropped as outranked, because they
  re-run on a cadence and it does not: for this writer the drop happens once
  and is never revisited, so without the line an operator asking why the chip
  never appeared would have nothing to read at any level. The name is also
  **reserved** at the agent ingest (above), which is what keeps that
  once-per-lifetime write from being overwritten by a probe's claim.
- **At most one write per mapping per gateway lifetime.** An in-memory claim
  keyed by the serving mapping id (`Target.RouteID`) is taken — test-and-set
  in one critical section, pinned by a 64-goroutine test that calls it
  directly — before the store is consulted at all, so a mapping already
  recorded costs one map lookup and a mapping that never speculates is never
  touched. The rank rule would drop a redundant write on its own, but asking
  it requires a READ, and a writer that leaned on the rank rule alone would
  query the database on every completion forever. The claim is never released,
  not even when the write fails: the cost is one lost observation until the
  next restart, which the next relayed completion re-observes, and releasing
  it would restore exactly the per-request query the claim exists to avoid.
  The write is best-effort throughout, following the opportunistic-metrics
  update it sits beside — the completion has already been delivered, and the
  row is information rather than part of the answer.

**An operator's verdict is permanent, and no probe can move it.** Every writer
asks `routing.WritableCapabilityRows` before it writes, and that function
permits a write only when `rank(incoming) >= rank(current)`: `manual` 3 >
`vision_benchmark` 2 >
`llama_cpp_props`/`ollama_api_show`/`legacy`/any unrecognised source 1 >
no row 0. Three consequences matter operationally. The vision checkbox in
`MappingForm.tsx` writes a `manual` row that neither probe path nor the
benchmark can ever overwrite — with no `metrics_locked` in the story at all;
the form writes it **only when the submitted value differs from the stored
row**, because `MappingForm` submits every field on every save and an
untouched checkbox must not be laundered into a permanent manual verdict by a
save that only changed a throughput figure. The vision **benchmark** outranks
a probe and replaces its `vision` verdict, but loses to an operator: that
ordering is the point, since verify mode asks the model to name the two colors
in a known test image and writes a definitive `no` when the answer does not
contain them (`answerContainsTokens`, `benchmark_runner.go`) — an actual
measurement of comprehension, where `modalities.vision`, what this probe
reads, only ever answers acceptance. And a probe still overwrites its own
earlier verdict or a migrated `legacy` one (rank 1 against rank 1), which is
what lets a verdict re-establish itself after someone swaps the upstream
binary underneath the mapping. The full rule, including why an unrecognised
source ranks as a probe rather than as a human, is
[ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped).

**The ingest side and the app-health side write ONE row set, and share what
matters rather than a guard list.** The runtimes cap and per-`spec_id`
ownership resolution with the same cross-server rejection exist ONLY on the
ingest path, because that path alone is handed a wire-supplied `spec_id`
with no other verification; app-health's `writeCapabilityRows` (behind both of
its passes) needs neither guard, since app-health resolves the mapping itself
by iterating its own applications rather than trusting a field an agent
supplied. What the two
DO genuinely share: best-effort so a write failure never rejects the sample
(or, on the app-health side, the probe pass); the shared
`WritableCapabilityRows` gate — the rank first, then compare-to-stored — so an
outranked verdict, or one that already agrees **at the same rank**, issues no
write at all, while a higher-ranked writer's agreeing verdict still lands
because the rank is itself new information; one atomic
`UpsertMappingCapabilities` per mapping, so a multi-verdict answer is never
half-applied; and no `metrics_locked` guard and no restamping of
`metrics_source`/`metrics_updated_at`. The two writers are
the gateway's own ingest-side `writeBackRuntimeCapabilities`
(`internal/gateway/agent_ingest.go`), gated on the identical
`runtime_model_probe` capability as the context and live-progress
write-backs; and the gateway's own `applyCapabilityWrite`
(`cmd/gateway/app_health.go`), called from both of `probeServer`'s probe
passes — the `{model}`-template branch (which, since issue #58, also reaches
an api-key-protected child through the router's `GET
/upstream/{model}/props` passthrough) and the single-probe branch, which fans
a **nameless** verdict set (capability evidence with no `model`/`model_path`
in the body) out to every mapping of the one-endpoint application, mirroring
the live-progress nameless-entry rule above. A nil `Capabilities` on the wire
(an agent predating capability detection, a child not yet probed
conclusively, or a `stable_diffusion_cpp` or `audio_cpp` child whose
`sdcpp_capabilities` or `audiocpp_models` report the agent withholds because the
gateway does not declare `capability_source_sdcpp` or `capability_source_audiocpp`)
and an all-empty one (detection ran, determined
nothing) are both "no write," but they are different facts a
pointer field can distinguish and a bare struct cannot — why
`sample.RuntimeSample.Capabilities` is `*Capabilities`.

**vLLM and TGI are not covered, and there is no HTTP surface left to probe
for either.** vLLM's `/v1/models` `ModelCard` carries no modality field, its
tool-call flags have been invisible over HTTP since v0.18.0, `/server_info`
needs `VLLM_SERVER_DEV_MODE=1` set on the server itself (an operator choice
this probe cannot make on their behalf), and `vllm:mm_cache_*` being
registered unconditionally in `/metrics` means its mere presence proves
nothing about the loaded model. TGI's `/info` has no modality or tools field
at all, and its `model_pipeline_tag` is nullable and hub-controlled rather
than a build fact. Both applications' only capability coverage stays the
pre-existing vision **benchmark** (an actual image request, not a document
read) — recorded here so the gap is not re-discovered and re-litigated by a
future reader.

**Correctness comes from a retry.** No live figure may fail, delay or alter a
request, so a schema rejection is made a *non-event* rather than predicted: an
upstream that refuses the two parameters is re-asked once without them, and
the stream proceeds minus one advisory number. Three guards, all of which must
hold, are what make that retry invisible to the client:

1. the parameters were actually sent — a request that never carried them is
   never retried, so an ordinary 400 keeps its meaning;
2. the failure is of the schema-rejection class: a 400 or 422 status, or an
   in-stream error frame (some OpenAI-compatible proxies report a refused body
   as an SSE error event after a 200). Never 503, which means
   `ErrUpstreamStarting` and is consumed by the load runner, and never any
   other status. Never an agent router frame whose `code` is an
   `EnsureRunning` failure (`runtime.start_timeout`, `runtime.start_failed`,
   `runtime.admission_blocked`, `runtime.not_permitted` or
   `runtime.model_not_managed`, [Agent-Managed Model Runtime
   §4.3](agent-runtime-manager.md#43-stable-error-codes)) either: the router
   sends those once its heartbeat has committed a 200, and a retry would
   repeat the `EnsureRunning` call, a second start of the child included.
   `runtime.upstream_gone` stays in the class, because it is how the router
   reports the child's own non-2xx after that commit, including a rejection of
   the parameters. The frame's `code` is decoded as
   raw JSON, so a numeric code (vLLM) still counts as an error frame;
3. nothing has been emitted yet — an explicit boolean set on the first
   *successful* emit, so the invariant is checked rather than inferred from
   where the code sits.

Since the non-2xx check runs before the first emit, guard 3 holds for a
rejected status by construction: nothing has been written to the client and
nothing reported to the flavor handler, so the already-sent `200` +
`text/event-stream` headers stop being a liability — there is no failure to
report. Dropping the parameters restores `stream_options` to exactly
`{"include_usage": true}` rather than deleting the key, because `include_usage`
is what makes the terminal usage chunk arrive at all and every
completed-request figure depends on it.

**A negative-only memo** keeps the cost of a genuinely incompatible upstream at
one wasted round trip per serving mapping per TTL instead of one per request.
It is keyed by `RouteID` (the serving mapping id), bounded, concurrency-safe,
expires after 5 minutes — the house TTL for a volatile negative — and is
consulted before the parameters are added; an empty memo means "send them".
It records **only** that a target rejected the parameters, never that one
supports them, and that asymmetry is the safety property: a stale *negative*
costs at most a missing advisory number, which the row already renders as the
shared "never measured" em dash, and heals when the TTL expires, whereas a
stale *positive* would send the parameters to an upstream that answers 400 —
the dead stream this design exists to eliminate. There is therefore no
positive entry that could go stale.

The memo now has **two writers and two readers, on two endpoints**, reached from
outside `internal/provider` through the exported
`provider.LiveProgressRejectionMemo` seam: `CompleteStream`'s retry and its own
guard, plus `proxyNative`'s 400/422-after-injection branch and the sixth
condition on the Responses injection. The shared object is the OBSERVATION, not
the predicate — `wantsLiveProgress` is still never consulted on the passthrough
path, and `continuous_usage_stats` is still never sent there. What makes sharing
one memo across two endpoints that send different parameter sets acceptable is
the negative-only asymmetry above: the over-broad direction (a translate-learned
refusal suppressing a passthrough injection that might have been tolerated)
costs a display figure for at most one TTL.

**Native passthrough gets neither of `CompleteStream`'s parameters — and gets the
live figures its own relayed frames can support, which is not the same
statement.** `stream_options.continuous_usage_stats` is never added on this path
at all, and `timings_per_token` is added only under the operator's per-endpoint
opt-in and the five other conditions the gate applies (see "Two rules on this
path must survive any later change" above) — never through `wantsLiveProgress`,
whose verdict describes the *completion* endpoint's parameter schema and which is
deliberately not reused here. Everything else `proxyNative` forwards is the
client's own body, with the `model` field losslessly rewritten and nothing else
touched. A **buffered** passthrough request
allocates no `Progress` counter for its `ActiveRequest`, and `liveProgressDTO`
resolves it to "not measured" exactly as it does a non-streaming translated
call — nil deliberately, not an allocated permanently-zero struct. A
**streaming** one does allocate a counter, and what it can then honestly report
is the per-flavor table above. Everything native passthrough reports comes from
reading the *response* rather than from asking for anything extra in the
request: `mergePassthroughUsage` now also reads llama.cpp's `timings` object off
the Responses shape, and — for the Anthropic shape, which carries no timings on
any frame, and for the OpenAI Responses shape when the frames carried no rate
(OpenAI's platform and the Codex backend report no `timings`, and neither does
Strata's `strata serve`) — `usageScanner`
derives a rate from the exact output-token count over the generation window
(first content frame → last observed byte), mirroring the benchmark runner's
own arithmetic — literally the same `minGatewayRateWindow` floor, not merely
a similar one: a window under 50 ms is suppressed rather than divided into,
for the same reason the live-progress cell above suppresses one (a warm pass
whose whole completion arrives microseconds after the first byte would divide
an exact count by ~0 and yield an implausible rate).

**The Responses derivation applies to every target, and its window opens at the
first token of any kind.** Until #426 `derivesGatewayRate` admitted the Responses
flavor only for a vendor target and left a self-hosted upstream without `timings`
at `0` ("the server did not say"). That left every Codex request to Strata's
`strata serve` unrated while Claude Code to the same server was rated, so the
gate is gone: the derived window is the same measurement the Anthropic path
already records. An upstream that reports a rate keeps it: the derivation only
runs when no frame reported a non-zero `predicted_per_second`
(`takeLastNonZeroF` substitutes the frames' own rate first). Chat Completions
derives nothing; its self-hosted upstreams report `timings`. For both flavors the figure also needs
the authoritative terminal frame (below) and a non-streaming body derives
nothing, since a buffered body has no content frame and so no window. The
Responses content frames that open the window are **four**:
`response.output_text.delta`, `response.reasoning_text.delta`,
`response.reasoning_summary_text.delta` and
`response.function_call_arguments.delta` — the summary delta is the one the
OpenAI platform and the Codex backend actually stream for a reasoning model, and
it is counted so that the window covers the reasoning phase (the output-token
count includes reasoning tokens; see the verify-live caveat for a client that
requests no summary in §8.4.1, "Vendor-account rows"). The first-content stamp
this scan publishes is the same one the live TTFT cell reads, so the TTFT cell's
frame list above gained the summary delta with it. The translate path derives its
own figure in `recordUsage` instead; the full rule, the statistics it enters and
the routing input it deliberately does not reach are in §8.4.1.

That derived rate requires an **authoritative terminal usage frame**
(`isTerminalUsageFrame`, defined per flavor beside the content-frame
definition it mirrors), not merely a non-zero output-token count.
`mergePassthroughUsage` max-merges every usage object it sees into one field,
so it cannot tell Anthropic's `message_start` snapshot — whose
`output_tokens` is a placeholder of 1 — from a real `message_delta` total;
`message_stop` does not qualify either, since it is terminal but carries no
count at all. Without that gate, a stream that closed cleanly but reported
only `message_start` would derive `1 / 20s` and present it as measured. This
is the same "only from an exact count" rule the rest of the feature applies,
aimed at *which* count is authoritative.

**A recorded RATE also comes from that authoritative frame, never from the
running max.** The max is the correct merge for every *count*
`mergePassthroughUsage` holds — input/output/total/cached tokens and
`timings.draft_n` are monotone over a turn, so the max IS the final value, which
is what lets the scan work fragment by fragment — and the wrong merge for the
two *rates*: llama.cpp's `prompt_per_second`/`predicted_per_second` are
cumulative averages over the generation, so `predicted_per_second` falls as the
KV cache grows while swinging frame to frame, and the max of such a series is a
mid-stream PEAK. `usageScanner` therefore keeps the rate the frames report for
*themselves* (`takeFinalRates`) beside the accumulator and hands that to the
recording path: the authoritative frame's own figure where one arrived, and the
last rate the stream reported where none did.

**The bias, and the flag that exposes it, are measured rather than inferred** —
on the operator's deployment, llama.cpp build `b10448-ad1de39e0` serving an MTP
model, reached through the server-agent's runtime router. Figures from that
build on that deployment; not a general guarantee about every llama.cpp build,
and the emit side is one deployment. The figures below come from SEPARATE
requests, so each bullet says which run it belongs to.

- **The precondition needed no gateway change at the time this was measured.** A
  client that sets `timings_per_token` itself has the flag relayed untouched, and
  that is still true — but it is no longer the only way the flag reaches the
  upstream, since the operator's opt-in injects it under the gate above. Measured **direct to the runtime router**, with the flag set:
  **39 of one 48-frame Responses stream's frames carried a top-level `timings`
  object** — on `response.reasoning_text.delta` and
  `response.output_text.delta` alike. The **same prompt replayed without the
  flag** produced **exactly one** timings-bearing frame: the terminal
  `response.completed`. (A replay, not the same request — a request either
  carried the flag or it did not.) So the peak is reachable on any request that
  carries the flag, whoever put it there, and this substitution is a measured
  no-op only for traffic that carries none.
- **The defect, end to end through this gateway.** A **second, separate
  request**, this one relayed **through the gateway**: 41 timings-bearing
  frames, whose terminal frame reported `predicted_per_second = 47.389` while
  the maximum over them was `52.200` — and the gateway recorded
  **52.200240121104564**, the peak, **+10.2 %**, into the routing EWMA below.
- **The series is a sawtooth, not a monotone decay:** `0.0, 16.62, 33.24,
  49.86, 34.06, 42.57, 51.09, …`, so the max can sit anywhere in the stream.
  Another run peaked at `53.222` mid-stream against a terminal `48.490`.
- **`prompt_per_second`'s max EQUALLED its terminal value in both runs that
  reported a terminal figure**, which is why only one of the two fields shows a
  measurable bias: taking `prompt_per_second` from the same frame is defensive,
  not corrective.
- **`draft_n` survives on the terminal frame with the flag set** (28 on the
  measured run), so nothing about `speculation_observed` (§ above) changes.
- **The flag's effect reproduces, an explicit `false` is honoured upstream, and
  the wire cost is 2.49×.** A third set, measured **on 2026-09-12** on the same
  build and deployment: the same prompt run three times, all three terminating
  at the same `output_tokens: 60`.

  | outgoing body | data frames | frames carrying `timings` | bytes |
  |---|---|---|---|
  | `"timings_per_token": true` | 68 | **59** | 28 463 |
  | key absent | 68 | **1** (terminal only) | 11 412 |
  | `"timings_per_token": false` | 65 | **1** (terminal only) | 10 614 |

  Two facts the rest of this section leans on come from that table and nowhere
  else. **llama.cpp treats an explicit `false` exactly as it treats an absent
  key** — which is why the injection tests for the key's PRESENCE rather than
  its value, and why a client that sends `false` keeps its own body and defeats
  the operator's switch for its own requests. And **2.49× is the wire cost of
  the flag for an identical generation** — fields the client never asked for on
  frames it must parse, which is the whole reason this is an operator's switch
  rather than a default, and the size of what a later response-side strip would
  recover.
- **An unknown top-level key is not rejected, which is why there is no retry.** A
  `/v1/responses` request on the same build carrying `"zzq_not_a_real_key": true`
  answered with an ordinary completion body rather than an error object:
  llama.cpp's request schema is pull-based, so a key nobody asks for is never
  inspected. A retry without the flag would therefore be code that no upstream
  this repository can point at would ever fire — the streaming run in the table
  above carried the very key that gets injected and was not rejected either. The
  residual that an OLDER build might reject it is recorded on the risk register
  ([Risks & Technical Debt §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

Four properties of the substitution are deliberate, and pinned:

- **Only the rates are taken.** A *count* taken from the authoritative frame
  would lose Anthropic's input tokens outright (`message_start` carries them,
  `message_delta` does not) and would zero a Responses stream's `draft_n`
  whenever the terminal frame omits the key, which llama.cpp does unless it
  drafted.
- **The capture is FROZEN by the FIRST authoritative frame** — the only one
  `scan`'s per-payload loop is guaranteed to reach, since the loop's own
  condition includes `!haveTerminalUsage`. No *later* frame has that guarantee:
  with no live counter attached the loop stops as soon as both flags are set
  while the accumulator merge continues for every remaining chunk, so a capture
  left open past that frame would make the recorded rate depend on whether the
  row happened to be displayed. For `openai_responses` first and last coincide
  (`response.completed` occurs once per response); for `anthropic_messages`
  EVERY `message_delta` is authoritative, and freezing at the first is what
  keeps that difference from mattering. *Before* that frame the capture is open
  by design, and the same condition is what makes that free: while no
  authoritative frame has arrived, `!haveTerminalUsage` keeps the loop running
  for every payload anyway — so the case where the latest rate decides the
  recorded figure is exactly the case where the loop already runs throughout,
  counter or no counter.
- **The choice deliberately does not live inside `mergeResponsesUsage`.** That
  function is also `publishProgress`'s per-frame reader, and per-frame is the
  live column's *feature* for the very same falling-average reason — a running
  max would pin the panel at the stream's peak and never let it come down. A
  max-versus-latest decision baked into the merge would silently take that
  away and blank the live rate cell for a client-timings stream. The
  substitution is likewise a no-op for `anthropic_messages` by construction:
  `mergeAnthropicUsage` writes no rate field at all (its `anthropicUsage`
  struct has none, because llama.cpp attaches no `timings` to any Anthropic
  frame), so the derived-rate gate above opens in exactly the same cases as
  before.
- **A response with no authoritative frame records the LAST rate its own frames
  reported**, never the accumulator's max. What that governs is the **truncated
  flagged stream**: partial `timings` and no `response.completed`. Such a
  response has no final figure, but it does have a last measured one, and a
  peak is no more acceptable there than on a complete stream. **Which surface
  that reaches depends on the recorded status, and the two shapes must not be
  conflated.** A truncated stream reaches routing when it ends **cleanly at
  200 without a `response.completed`** — a `response.failed` or
  `response.incomplete` terminal event (this repo's own translate path emits
  `response.failed`, `inference_complete.go`), or an upstream that simply
  stops: `nativeTerminalStatus` records those `status = "success"`, and the
  EWMA feed below is gated on success, so their rate is a routing input like
  any complete stream's. A **client disconnect, a copy error or an idle
  timeout** is recorded `status = "error"` by that same function, so its rate
  reaches only the **Activity row** — where a peak is still a misreport, just
  not a routing one. The `…ShowsTheUpstreamRate` fixture models the clean-close
  shape, which is the one this rule earns its routing justification from.
  **The residual is that this value is
  the generation's last measurement, not its completed average:** a stream cut
  off early reports the rate as of the moment it stopped, which is the most the
  wire ever said. A **buffered** body needs no rule of its own — one payload
  makes its own figure trivially the latest — and would not need protecting even
  if it did: on this repo's own account of which shapes carry `timings`
  (`parsePassthroughUsage`, and the `speculation_observed` paragraph above), the
  non-streaming `/v1/responses` body carries no `timings` object at all, so
  there is no buffered Responses rate to lose. A **zero** never overwrites a
  rate already held, in either direction (`takeLastNonZeroF`): the measured
  per-frame series above opens at exactly `0.0`, so "this frame reported nothing
  yet" must not erase what the stream did report, and a captured 0 must not
  overwrite a figure the capture never saw — which is what keeps the
  flavor-agnostic substitution a no-op for `anthropic_messages` by construction
  rather than by assumption.

**The same gate still governs the frame's own `OutputTokens`, and no longer
governs the live column alone.** `usageScanner.publishProgress` publishes **this
frame's** `OutputTokens` to the live counter only from an authoritative frame,
for a sharper version of the identical reason: the recorded row can tolerate a
placeholder because it is presented as a *count*, whereas `liveProgressDTO` would
divide that `1` by the generation window and DISPLAY the quotient as a measured
*rate* for the rest of the stream. What a **non**-authoritative frame may publish
is the separate `LiveOutputTokens` — llama.cpp's `timings.predicted_n`, a number
the upstream reported for **itself** rather than a placeholder the merge cannot
distinguish. That is the whole reason the two travel in different fields: the
gate exists to keep a placeholder off the live column, and an upstream's own
per-frame count is not one. One predicate, one definition per flavor, three
consumers — the derived rate, the frame that freezes the recorded rate's
capture, and the live count — so the predicate's Responses branch has three
readers of its own (the live count, the rate capture above, and the derived rate
that every Responses target now takes).

**A gateway-measured prompt rate (#426).** Neither Anthropic frames nor a
`strata serve` Responses stream carry `prompt_per_second`, so for those two
flavors `usageScanner.usage()` derives `PromptPerSecond` when no frame reported
one: the prompt tokens the upstream actually **processed** divided by the **time
to first content**. Processed is the canonical `InputTokens` minus the cache-read
`CachedTokens` — fresh input plus cache creation for Anthropic (Strata's
Claude Code turn `1 + 25` of `1 + 25 + 20855`), `input_tokens` minus
`input_tokens_details.cached_tokens` for Responses — because a cache read costs
no prefill. The window opens at `upstreamSentAt`, which `proxyNative` stamps
immediately before the upstream round trip (`setUpstreamSentAt`, vendor and
self-hosted alike), and closes at the first content frame. It needs a send
timestamp, a content frame, the authoritative terminal frame, at least
`minGatewayPromptRateTokens` (256) processed tokens — below that the time to
first content is mostly fixed latency, not prefill — and the same 50 ms
`minGatewayRateWindow` floor; a buffered body has no first-content stamp distinct
from its end and stays `0`. An upstream `prompt_per_second` always wins.

The figure is time-to-first-token based and includes network and any upstream
queueing, so it errs **low** when the upstream reports its cache reads. An
upstream that reuses a prefix cache **without** reporting it (vLLM without
`--enable-prompt-tokens-details`, llama.cpp slot reuse) makes it read **high**:
the count then includes tokens that were never processed. That is why it is
**analytics-only**: the scanner marks it (`Usage.PromptPerSecondGatewayMeasured`,
not serialized), `recordUsage` writes it to the usage row (Activity, Stats)
and passes a prompt sample of `0` — "no sample" to the store — to
`UpdateMappingOpportunisticMetrics`, so it never reaches `PromptTokensPerSecond`
or the scorer's prompt bonus. An upstream-reported prompt rate feeds the EWMA as
before.

The gate is not cosmetic, because a **recorded rate is a routing input**. Where
the serving application has opportunistic metrics enabled, `recordUsage` feeds
a successful request's `TokensPerSecond`/`PromptPerSecond` into the mapping's
throughput EWMA (`UpdateMappingOpportunisticMetrics`) and stamps
`MetricsSource = "opportunistic"`, and those figures are read back by the
scorer and by a group's `MinTokensPerSecond` gate (§ routing). Before this
change `Usage.TokensPerSecond` was always 0 on the passthrough path, so that
feedback never fired for Codex/Claude-Code traffic; now that passthrough
reports a rate, it can contribute — which is why the rate it reports must come
from an exact, authoritative count and never from a placeholder. The window
floor above matters here for the same reason: an implausible passthrough
sample would blend into that EWMA and stay there until enough real samples
diluted it back out. A vendor Responses derivation does not widen that surface:
the EWMA feed needs the serving application's opportunistic-metrics opt-in
(`Target.OpportunisticMetrics`), which no vendor target carries, so a derived
vendor rate is stored and displayed but never blended into routing. A
self-hosted one does (#426): the derived Responses generation rate reaches
`GenTokensPerSecond` of an opted-in mapping exactly as the derived Anthropic
generation rate always has. The gateway-measured prompt rate does not: it is
analytics-only (above), so `PromptTokensPerSecond` stays fed by upstream-reported
rates and benchmarks alone. The usage row carries no rate-source column
(`tokens_per_second_source` exists only on the live running-connections row).

**The benchmark runner's own copy of this floor (`benchmark_runner.go`'s
`streamOnce`) matters MORE than either of the two above, because its result
is never blended.** `measureMapping` feeds `streamOnce`'s output straight into
`UpdateMappingBenchmarkMetrics`, which **overwrites**
`mapping.GenTokensPerSecond` with every positive sample — not the EWMA blend
`UpdateMappingOpportunisticMetrics` applies to a live sample. A single
implausible benchmark sample (the same "completion arrives microseconds after
the first token" condition the other two sites suppress) would therefore
replace the routing value the scorer and a model group's `MinTokensPerSecond`
gate read outright, with nothing left to average it back out — worse than a
one-poll display glitch (the live cell) or one contribution among many to an
EWMA (the passthrough path), both of which self-correct on their own.

That scanning was deliberately moved off the response-capture
tee buffer (bounded at `captureMaxBytes`, ~1 MiB) onto its own incremental scan
fed directly from every chunk as it is copied to the client
(`passthrough_usage_scan.go`), because the capture cap was silently dropping
even the FINAL token count on any passthrough response that ran long — a
correctness bug independent of throughput, not merely a live-progress gap. The
**streaming** path gets that for free: every frame is scanned as it passes, so a
terminal usage frame beyond the cap is still seen. A **buffered** body has no
frames to scan incrementally, so the scanner must hold the whole value and read
it once at `finish`; it stays within a bounded trailing window (a small multiple
of `capBytes`) by keeping only the value's tail once the body overflows the cap,
then recovering the `usage` object from that fragment — these APIs place it at
the END of the object — rather than dropping the carry, which had lost the count
and the request's whole token budget together (issue #91).

**Refresh cadence: a 2s poll, not an SSE push.** The rest of Activity refreshes
off the `usage.Broker`'s payload-free doorbell (§8.4.2): a write calls
`Publish()`, and every subscriber just re-fetches its own scope — no data
crosses a user boundary through the broker itself. That invariant is exactly
why the live counters cannot ride the same doorbell: putting a number on the
frame would give the broker a payload for the first time, which it is built
not to carry. Instead, while at least one request is in-flight, the portal
polls `GET /api/portal/usage/active` every 2 seconds (`ACTIVE_POLL_MS`,
`useActivityData.ts`) rather than the codebase's usual 3s polling interval,
because the same row's elapsed-time column ticks every second and a 3s data
poll would make the throughput cell visibly lag its own row. Polling more
often via extra broker pokes was rejected as the *most* expensive option, not
the cheapest: a pathological poke per streamed token would be a scope-blind,
server-wide fan-out costing several HTTP requests per open Activity tab, and
it would also corrupt the SSE-driven "N new requests" pill, which counts
*doorbells* rather than deltas — a single ten-second stream would then look
like dozens of new requests.

### 8.4.4 Energy attribution

Energy is **not** computed at request time — `recordUsage` always inserts
`energy_wh=0, energy_source=""`, and a separate ticker,
`Server.StartEnergyReconciler` (`energy_reconciler.go`, default interval 15s, env
`OP_AI_GATEWAY_ENERGY_RECONCILE_INTERVAL_SECONDS`), drains events whose
`energy_source==""` and whose request window has *settled* (finished at least
`OP_AI_GATEWAY_ENERGY_SETTLE_SECONDS` ago, default 10s — long enough for
telemetry/sibling events to land) but is still inside a bounded backfill horizon,
so a persistently un-priceable event is retried rather than forever. Idempotency
comes from that same `energy_source==""` selector: every event the reconciler
touches is stamped (even a zero-Wh "modeled" fallback, and even a row no tier
could price at all — see `unpriceable` below), so a re-run never reprocesses
it.

`ComputeEnergy` (`energy_engine.go`) is a pure, tiered hybrid — it always produces a
result:

```mermaid
flowchart TD
    Start["Un-priced usage.Event<br/>(energy_source == '')"] --> T1{"Tier 1: measured<br/>Continuous power-telemetry<br/>coverage of [start,end]?<br/>(max gap 2× the 1s cadence)"}
    T1 -->|yes| M["Integrate ∫ power(t)/concurrency(t) dt<br/>over the request's own window,<br/>shared with concurrent sibling requests"]
    T1 -->|no| T2{"Tier 2: estimated<br/>Server.EstimatedWatts set?"}
    T2 -->|yes| E["Integrate a flat wattage × PUE,<br/>same concurrency-sharing model"]
    T2 -->|no| U{"Is the row token-metered?<br/>(billing_unit == '')"}
    U -->|yes| T3["Tier 3: modeled<br/>Wh = coeff × OutputTokens<br/>(mapping coefficient, else system default)"]
    U -->|no| X["unpriceable<br/>NOT a tier: no tier could apply.<br/>0 Wh, stamped, terminal"]
    M --> Result["EnergyResult{WhTotal, WhMarginal, Source}"]
    E --> Result
    T3 --> Result
    X --> Result
    Result --> Idle["WhMarginal subtracts an idle baseline:<br/>operator IdleWatts override,<br/>else idleTracker's rolling-minimum estimate"]
    Idle --> Store["UpdateUsageEventEnergy(id, WhTotal, WhMarginal, Source)"]
```

Concurrency sharing (`concurrencyBreakpoints`) divides power among every other
event on the same server whose own `[CreatedAt−latency, CreatedAt]` window
overlaps the target's, so N simultaneous requests split one server's draw N ways
rather than each claiming the full reading. `WhMarginal` additionally subtracts an
idle-power baseline — either an operator-configured `AIServer.IdleWatts`, or,
absent that, the emergent estimate from `idleTracker` (`energy_idle.go`): an O(1)
per-server rolling **minimum** of observed watts over a trailing window (default 1h,
env `OP_AI_GATEWAY_ENERGY_IDLE_WINDOW_SECONDS`), fed by `ingestTelemetrySample`
right after every persisted telemetry sample. A measured Tier-1 event also
EWMA-calibrates its mapping's `energy_wh_per_token` coefficient (alpha 0.2), so
Tier-3 estimates for that mapping improve over time from real Tier-1 observations.
A Power Usage Effectiveness (PUE) multiplier (`effectivePue`) is applied
on top of the server-watts figure of Tier 1 (each measured reading) and Tier 2
(the configured `EstimatedWatts`) alike: the server's own configured value,
else the system default, else 1.0. The facility's overhead does not depend on
whether a server's own draw was measured or configured, so a server that drops
from Tier 1 to Tier 2 keeps its PUE, and the idle baseline is subtracted from
the PUE-scaled draw in both tiers. Tier 3 has no PUE: its coefficient is
calibrated from Tier-1 energy, which already carries it.

**Tier 2 applying the PUE is a behaviour change** (it came with the RPC cluster
mode's per-host parts, which price a member's share by Tier 1 or Tier 2 and must
treat both alike). Before it, Tier 2 integrated the raw `EstimatedWatts` and
only Tier 1 was scaled. So on a server with `EstimatedWatts` set and an
effective PUE above 1, every row priced by Tier 2 since the change carries that
factor more energy and cost than an equal row before it. Rows stamped before the
change are never re-priced (a stamped event is final), so a report or a
`CostBudget` period that spans the change shows a step on such servers, and a
budget tightens mid-period by the PUE factor for the rest of it. Servers with
power telemetry (Tier 1) and servers with a PUE of 1 see no difference.

**Per-host energy parts (llama.cpp RPC clusters).** A cluster request is
served by its head and the RPC members the head drives, each on its own host.
No per-process power exists, so a member's share is a share of its host's
power, split over every request that host served in the window.

- **Member set, fixed at completion.** `recordUsage` (`recordClusterHosts`)
  asks whether the target mapping is a cluster head (the instance source's
  cached spec entry, whatever its age, since routing read it when it chose the
  target; the store is read only for a mapping with no entry) and, if so, writes `usage_event_hosts` rows for the
  head's server (`role = head`) and every member server whose session record
  (`rpc_sessions`, head instance 0) is in force at the event's `created_at`
  (`role = member`). Sessions and `created_at` are both the gateway's own
  clock. `UsageEventsForServerWindow` returns an event both for its own host
  and for every server it lists, so a member host's own requests and the
  cluster requests that used it share that host's power, and the result does
  not depend on which of them is priced first.
- **Parts.** The reconciler prices the head's share exactly as any request
  (`ComputeEnergy` over the head's samples, siblings, configuration, PUE and
  idle baseline) and each member's share with `ComputeEnergyPart` over that
  member host's own inputs. A part uses Tier 1 or Tier 2 only: Tier 3 prices a
  whole request from its output tokens and cannot express one host's share. A
  member with neither telemetry coverage nor `EstimatedWatts` (or whose server
  was deleted) is a 0 Wh part with source `member_unpriced`. A member's
  telemetry gap over 2 s, samples not yet ingested, or a skewed agent clock
  that moves its samples out of the window drop that part to Tier 2; there is
  no skew correction, so the server DTO shows each agent's clock offset
  (`clock_offset_ms`: the agent's time stamp on its latest sample minus the
  gateway's receive time, signed, positive when the agent runs ahead). The
  portal shows it as a diagnostic in the System group of a server's hardware
  view, beside the agent version, and flags an offset above 2 s, the gap
  tolerance a part's coverage already allows.
- **Combining.** The parts are stored in `usage_event_energy_parts` before the
  event is stamped (a stamped event is never priced again). `energy_wh` and
  `energy_marginal_wh` are the parts' sums and `energy_source` the weakest
  part (`measured` > `estimated` > `member_unpriced`); `member_unpriced` says
  the figure lacks a host's share and is a lower bound. When the head itself
  falls to Tier 3 (or `unpriceable`), the request is priced by that result
  alone and gets no parts: the per-token coefficient is calibrated from
  whole-cluster energy, so adding member parts would count them twice. A
  single-host request never gets parts. Whenever a request listing other
  hosts is stamped without parts, parts an earlier, unstamped attempt wrote
  are removed first; a failed lookup or parts write leaves the request
  unpriced, and the retry replaces its parts.
- **Calibration** fires only when the combined source is `measured`, i.e.
  every part was measured, and then learns the whole cluster's marginal energy
  per output token. A request on a cluster head's mapping without parts (its
  member list could not be recorded, or no member was in session) measured
  the head's share only and never calibrates.
- **Formation energy.** A request that waited while its cluster formed has a
  window that covers the formation, so each host's formation draw falls into
  the parts of the requests that waited, as a single-host cold start does.
- **Visibility.** Parts feed only aggregates and costs: the request rows and
  their owner stay as they are (`host` is the head's server), and a member
  server's share appears only as aggregated Wh and cost under that member
  server, never as another principal's request detail (§8.4.5).

**Tier 3 is a TOKEN-ONLY surface, and a non-token row is stamped
`unpriceable`.** `Wh = coeff × OutputTokens` is denominated in watt-hours per
*token*; there is no honest way to evaluate it for a request whose measure is
an image or a second of audio (§8.4.1). So `modeledEnergy` opens with a guard
keyed on `ev.BillingUnit != usage.BillingUnitTokens` and returns a **fourth**
`energy_source` value, `unpriceable` — provenance rather than a tier, meaning
*no tier could apply*. Tiers 1 and 2 are token-blind and still price such a row
whenever their own preconditions hold, so only a **Tier-3-only host** on a
non-token row ends up here. The guard lives inside `modeledEnergy` rather than
at a caller because Tier 3 has **two** entry points — `ComputeEnergy` and
`reconcileEnergyEvent`'s deleted-server shortcut — and a guard on one of them
is not a guard. It is keyed on the unit and deliberately **not** on
`OutputTokens == 0`: that confines the new value to rows which cannot exist
before v81, leaves every token path byte-identical (including the zero-
coefficient row that is pinned as desirable), and *respects* the XOR instead of
trusting it — a producer bug leaving `OutputTokens` non-zero on an image row can
then never be multiplied by a Wh-per-token coefficient.

**The stamp is mandatory, not optional, and the argument is about starvation
rather than tidiness.** `UnpricedUsageEvents` selects on
`energy_source == ''`, oldest-first, `LIMIT 500`, over a 168h horizon. Leaving
a never-priceable row at `''` would not merely accumulate a backlog: such rows
occupy the **oldest end of every batch**, so the reconciler stops reaching
newer events altogether — including token rows Tier 1 would have measured
perfectly. The only real choice is *which* non-empty string, and `modeled`
would claim a derivation that never happened. `unpriceable` is terminal by
design: the stamp removes the row from the selector, which is exactly what
keeps the reconciler idempotent. It is not irreversible, though —
`UpdateUsageEventEnergy` writes by id with no source predicate, so a later
mechanism can re-stamp these rows.

**The operator remedy is `estimated_watts` on that server.** Tier 2 is
time-based and concurrency-shared, so it prices *every* endpoint kind at once,
dimensionally honestly, with no new column and no per-family coefficient. That
is the answer to "my image requests show no energy", and it is a one-field
change.

**Any future per-unit coefficient must carry its own declared unit and apply
only on an exact match** against the row's `billing_unit`, with a mismatch
yielding **0 Wh and never a wrong Wh**. A bare coefficient with no declared
unit is the same lie a scalar `units` column would have been, moved to the
pricing side — see
[ADR-041](../09-architecture-decisions.md#adr-041--a-billable-measure-is-a-unit-quantity-pair-never-a-scalar),
which also records why synthesizing an `OutputTokens` value to make Tier 3
answer is the one shortcut that must never be taken here.

**The EWMA calibration is likewise token-only, explicitly.** A measured Tier-1
event calibrates its mapping's `energy_wh_per_token` only when
`ev.BillingUnit == usage.BillingUnitTokens`. That conjunct is written out rather
than left implied by `OutputTokens > 0`, because dividing `WhMarginal` by
`billing_quantity` is the second surface ADR-041 names: it would write a
per-image number into a per-token column and corrupt Tier 3 for every chat
request on that mapping.

### 8.4.5 Cost and currency

Cost is a **transient, read-time** figure — never a DB column, never touched by any
store scanner. The portal layer (`portal/service.go`) resolves each server's price
per kWh (`AIServer.PricePerKwh` when set, else the system-wide
`energy_default_price_per_kwh` setting) and derives `CostEUR = EnergyWh / 1000 ×
price` on `UsageStats`/`UsageGroups`/per-row reads.

**A request with energy parts is priced per part** (§8.4.4): its cost is
Σ part Wh / 1000 × that part host's price, so each member server's share is
charged at that member's own `price_per_kwh`. Every per-host sum honours
this: `EnergyByServer` and `UsageAggregateSince` left-join
`usage_event_energy_parts` and group by the part's host (a request without
parts by its own host), `UsageGroups` counts the request once in its own
host's bucket with the head part's energy and adds every other part's energy
to that part host's bucket in the same group, and the per-row cost reads the
page's parts in one call (`EnergyPartsByEvents`). The same read gives each
cluster row of the Activity list its `energy_parts` — every host's Wh, marginal
Wh, source and cost, shown in a tooltip on the energy and the marginal energy
cell (the marginal one without cost, which is priced on the whole draw); the
parts' marginal Wh sum to the row's `energy_marginal_wh`, a host without a
known idle draw contributing its whole draw. A member server the caller
may not see (the server list's rule) keeps its identity hidden ("Member N", no
name, no id) but shows its Wh, source and cost like the others: the row's own
cost contains its price, which is not secret from a requester whose request
it served. Its idle draw over the request is inferable too, as its Wh minus
its marginal Wh; that is accepted on the same reasoning as its price -- it is
a property of the host that served the request, shown to the requester it
served -- while its identity stays hidden. While
`usage_event_energy_parts` is empty, as on a gateway that never priced a
cluster request, these three SQL aggregates skip the parts join and price
every request on its own host, the same result without the join's cost. The
in-memory `usage.Recorder` mirrors the SQL stores.

**A member's share shows under the member server, aggregated only.** The
rule for every per-server aggregate is that a part counts under the server
that drew it:

- *Group by server.* `UsageGroups` returns a part on another host as a
  separate, energy-only `MemberParts` bucket (no request, token or time span),
  never merged into that host's own request bucket. Grouped by server, the
  portal re-keys such a bucket to the member server's current name, so the
  head's row carries the requests and the head part at the head's price, and
  each member's row the member part at the member's price, with a request
  count of 0 unless the member also served requests of its own.
- *Filter by server.* A stats or groups query filtered by server (`server`
  substring or exact `server_exact`) selects the requests that server served,
  as before, and then adds the energy the matching servers drew as members of
  other servers' cluster requests: the portal resolves the filter to server
  ids by the servers' current names, which only chooses whose parts are added,
  and passes the filtered query to `MemberPartEnergy`. The store sums the
  parts on those ids of the requests the server filter does *not* select,
  judged by the very predicates the base query uses (the request's own
  `server_name` snapshot and `host`), under the caller's scope and every
  other filter. So a request the filter selects counts in full in the base
  aggregate, its member parts included, and is never added again -- also when
  its server was renamed or deleted since. The supplement adds Wh and cost
  only, never a request, count or token. The request list (`Usage`) and the time series are
  unchanged: they show requests, and a member server served none of these.
- *Scope.* The supplement follows the caller's usage scope like every other
  usage read: a non-admin sees the member shares of their own requests only.
  There is no server-manager scope over other principals' usage, so a member
  server's manager sees foreign cluster shares only if they may already see
  those principals' usage. Each AI server also carries a
display-only `PriceUnit` (migration 37) so the operator's configured currency/unit
label round-trips even though the underlying figure is always computed in the same
base unit.

**Vendor cost is a second, separate read-time figure and does not enter `CostEUR`.** A
token-metered vendor row (`account_id` set) is priced from the price table into
`api_equiv_usd` and, for an api-key account or a priced subscription account (its share of the
plan fee, an estimate), `vendor_cost`; the `UsageStats`/`UsageGroups`
totals use `usage.Store.VendorTokenSums`, so a total never depends on a page of rows. It is
attached after `attachUsageCost`, writes none of the energy fields and is never stored
([External Vendor Accounts
§5.6](external-vendor-accounts.md#56-cost-price-table-and-api-equivalent)). The invariant
that the portal's cost and a `CostBudget` threshold agree therefore covers **`cost_eur`**
(energy), not the combined figure the portal shows in its cost column: **`CostBudget` and
the principal limiter stay energy-only** and no code path feeds vendor cost into
`UsageAggregateSince`.

**Budgets are no longer energy-only: vendor cost has limits of its own.** An admin vendor
budget on a user or service, and an owner's per-user and total caps on a vendor account,
cap the read-time vendor cost above, each per UTC calendar period and with a tolerance band
([External Vendor Accounts §5.7](external-vendor-accounts.md#57-limits),
[ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback)).
They differ from `CostBudget` on every axis that matters here:

- **Source.** Their spend is the vendor cost as the cost column prices it
  (`VendorTokenSums` priced by `priceBuckets`, in the limit's currency, converted with
  `currency_usd_per_eur`), not `UsageAggregateSince`. So the limit and the displayed vendor
  cost agree, the subscription share included, and a later price or factor change moves
  both.
- **Where.** They are checked after `Resolve` has picked a vendor account (`resolveTarget`),
  not at admission, and only for a vendor target; `PrincipalLimiter.Admit`, `Evaluate` and
  `Check` do not read them. A principal whose only limit is a vendor budget no longer takes
  the zero-config short-circuit, but its limiter reads no aggregate either, since none of
  its rate, quota or cost-budget limits is configured.
- **Band.** Past the amount a request passes with a warning until the tolerance is used up,
  and only then is it refused (`429 limit.vendor_cost_exceeded`).
- **Cache and failure.** A spend reading is cached for 30 s (a failed one for 3 s), the
  configuration for 30 s with invalidation on every write. A read failure fails open: the
  request is allowed with a `Failed` reading, which the client display skips without hiding
  the energy readings.
- **Memory driver.** The spend is read from the in-memory usage recorder, so vendor limits
  are enforced there too, from 0 after every restart.

A vendor reading joins the request's `LimitStanding` as kind `vendor_cost` after the check, so
the success writers describe it beside the energy readings ([Compatibility & Inference
§9.4](compatibility-and-inference.md#94-claude-code-display-of-the-gateways-own-limits) and
[§9.6](compatibility-and-inference.md#96-codex-display-of-the-gateways-own-limits)).

**`CostBudget` is enforced against a SECOND derivation of the same figure, and
`routing.Store.UsageAggregateSince` is its source of truth.** The read-time
path above is a display path: it computes cost in the portal layer, per row or
per bucket, and never stores it. The principal limiter cannot use it, because a
budget is a per-principal, per-calendar-period total rather than a per-row
figure. `UsageAggregateSince(principalType, principalID, since)` therefore sums
three things in the store — request **count**, `total_tokens`, and
price-weighted **cost** — over `usage_events` with `created_at >= since`,
matching `service_id` for a service principal and `user_id` for a user one, and
it re-derives the cost with the *same* per-host weighting (`energy_wh/1000 ×`
that server's own `price_per_kwh` when set, else the system-wide
`energy_default_price_per_kwh`) so a `CostBudget` threshold compares
apples-to-apples with every cost the portal displays. `PrincipalLimiter.Admit`
reads it through a 10s per-`(principal, period)` cache, and a store error is
treated as a **zero** aggregate — fail-open, since zero can never exceed a
positive threshold. The memory driver holds no `usage_events` at all (usage in
memory/dev mode lives in the non-persistent `usage.Recorder`), so it returns a
zero aggregate honestly: quota and budget enforcement is a
persistent-store feature by design.

`PrincipalLimiter.Check` is `Admit`'s spend half alone: the token quota and the
cost budget, over the same config and aggregate caches and failing open the
same way, without the rate bucket or the request quota. Its one caller is a
`/v1/realtime` session, which re-checks its principal with it every minute and
ends with close code 1008 on a breach; its row then carries the limit's own
code, `limit.token_quota_exceeded` or `limit.cost_budget_exceeded`
([Compatibility & Inference
§3.11](compatibility-and-inference.md#311-realtime-the-websocket-relay)). A
session's own consumption is not in the aggregate it reads until its one row is
written when it ends, so the session's maximum lifetime
(`OP_AI_GATEWAY_REALTIME_MAX_SESSION`) is what bounds its overrun.

`PrincipalLimiter.Evaluate` is `Admit` with its readings kept (`Admit` is a thin wrapper). After the rate check it
reads the aggregate of **every** configured limit through the same caches, before judging any breach, and returns an
`Admission`: the verdict and a `LimitStanding` with one `LimitReading` per configured limit (used, cap, period, reset).
A rate denial stops before any read and a principal with no configured quota or budget has no standing. An aggregate
read that fails gives a `Failed` reading: admission still fails open on it as before, but it is distinguishable from
zero used, and a standing with a failed reading is not reported to the client (a failed vendor cost reading is only skipped). The standing travels with the request, so
the response path does no store I/O. How Claude Code displays it: [Compatibility & Inference
§9.4](compatibility-and-inference.md#94-claude-code-display-of-the-gateways-own-limits); how Codex displays it: [Compatibility &
Inference §9.6](compatibility-and-inference.md#96-codex-display-of-the-gateways-own-limits).

All of that is the *configured* case. A principal with no limits never reaches
any of it: `Admit` short-circuits on the zero `routing.LimitConfig` — no
`principal_limits` row at all, or a row whose every field is zero — and allows
before the rate bucket and before any aggregate read, so the inert default
costs one cached config lookup and nothing else. See [Security, Authentication
& Authorization
§12](security-auth-rbac.md#12-delegated--resource-scoped-authorization) for
that short-circuit and for who may set a limit in the first place.

**Durable quota accounting comes from the usage_events ROW, not from
`Limiter.Record`.** This seam is easy to miss because three different things
count a request, at three different lifetimes:

1. **The rate bucket** is consumed inside `Admit` itself
   (`PrincipalLimiter.checkRate` increments its per-window counter before the
   request proceeds), so it is spent by the *attempt*, whatever happens next.
2. **`PrincipalLimiter.Record`** is an optimistic, **in-memory** bump of the
   aggregate-cache entry for each of the principal's configured quota/budget
   periods. It takes no context, does no I/O, and cannot fail; its only job is
   to keep pace with a dense burst between store reloads. A restart, a calendar
   rollover or the next 10s TTL expiry all discard it and reconcile back to the
   store. It is explicitly **not** a source of truth — which is also why it may
   pass `cost = 0`, that being exactly what a fresh read would return for a row
   the energy reconciler has not priced yet.
3. **The durable figure is derived entirely from the row.**
   `UsageAggregateSince` is a plain `count(*)` and `sum(total_tokens)` over
   `usage_events` (plus the per-host energy weighting for cost), with no status
   filter. If there is no row, there is no consumption — permanently.

`Limiter.Record` has exactly **one** call site, and it is inside `recordUsage`.
So the two counts stand or fall together with the row, and **a future handler
that writes its own response without going through `recordUsage` would pass
`Admit`, spend its rate bucket, and consume no durable request quota, token
quota or cost budget at all.** Nothing would fail; the principal's aggregate
would simply never see those requests. Any new inference-shaped endpoint
(#71, #68, #69) must therefore record a `usage_events` row — recording the row
*is* the quota write, and calling `Limiter.Record` instead would only warm a
cache that the next TTL expiry throws away.

Two further consequences of that shape matter for a non-token request
(§8.4.1). Its
`total_tokens` is `0`, so it consumes `RequestQuota` and `CostBudget` but can
never move `TokenQuota` — and that is the point: the alternative is
synthesizing a token count, which
[ADR-041](../09-architecture-decisions.md#adr-041--a-billable-measure-is-a-unit-quantity-pair-never-a-scalar)
forbids precisely *because* this sum is the quota source of truth. And its
`CostBudget` contribution is whatever energy attribution produced, so on a
Tier-3-only host it is `0` — the row is `unpriceable` (§8.4.4) and the budget
does not bite. The remedy is the same one-field change, `estimated_watts`
([§11.1](../11-risks-and-technical-debt.md#111-operational-risks)); there is no
quota or budget denominated in `billing_quantity`, and that gap is owned by
issue #119
([§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).

```mermaid
flowchart LR
    subgraph "Request time (synchronous)"
        A["Inference request served"] --> B["extractClientSession:<br/>session id/source/agent id"]
        B --> C["recordUsage:<br/>split input/cached/cache_write/output<br/>energy_wh = 0, energy_source = \"\""]
        C --> D["usage.Store.Record<br/>(usage_events row)"]
        D --> E["usage.Broker.Publish()<br/>→ Activity/Active SSE refetch"]
    end
    subgraph "Energy reconciliation (async, every 15s)"
        F["UnpricedUsageEvents<br/>(settled + within backfill window)"] --> G["ComputeEnergy<br/>(measured/estimated/modeled,<br/>else unpriceable)"]
        G --> H["UpdateUsageEventEnergy"]
    end
    subgraph "Read time (portal layer)"
        I["UsageStats / UsageGroups / row read"] --> J["resolve price per kWh<br/>(server override, else system default)"]
        J --> K["CostEUR = EnergyWh/1000 × price"]
    end
    D -.-> F
    H -.-> I
```

### 8.4.6 Comparison cost

The Activity view can price every token-metered request with an **API model of the user's
choice** and show it in an extra column, "would have cost" (`compare_cost_usd`), so a user
sees what the self-hosted models and vendor subscriptions save
([ADR-128](../09-architecture-decisions.md#adr-128--comparison-cost-is-priced-at-read-time-on-the-server-with-the-api-cache-split-simulated-per-conversation-chain)).
It is a read-time figure like the vendor cost ([External Vendor Accounts
§5.6](external-vendor-accounts.md#56-cost-price-table-and-api-equivalent)): never stored,
never in `cost_eur`, a budget or a limit. It is requested with `compare_model=<id>` on
`GET /api/portal/usage` and `GET /api/portal/usage/groups` (`/usage/stats` ignores it). The
model is priced with the effective table (`Service.priceTable`: the embedded or loaded list
plus admin overrides) through `Lookup("", model, "")`; one that resolves to no usable price
is `400 usage.compare_model_unknown`, answered before any query.

**The token split.** The API's cache is simulated, because the recorded split depends on
where a request ran. With the prompt `P = input_tokens + cached_tokens + cache_write_tokens`
the split is `input = P - read - write` and output as recorded:

| Row | read | write | estimated |
|---|---|---|---|
| `billing_unit <> ''` (image, audio) | excluded entirely: no compare value | | |
| Vendor row (`account_id <> ''`) with `cache_write_tokens > 0` | recorded `cached_tokens` | recorded `cache_write_tokens` | no |
| Other vendor row (`account_id <> ''`) | recorded `cached_tokens` | `P - read` | yes |
| Self-hosted row in a chain | simulated (below) | `P - read` | yes |
| Any other row (no chain) | 0 | 0 (all input) | no |

**The chain.** A chain is the set of rows with `account_id = ''`, `session_id <> ''`,
`billing_unit = ''`, a prompt above 0 (a failed request without usage does not touch the API
cache) and a `session_source` of `claude-code`, `codex`, `chat` or `header`. They are
partitioned by (`user_id`, `session_id`, `agent_id`, `COALESCE(NULLIF(requested_model,''),
model)`) and ordered by start, `created_at - latency_ms` in milliseconds (`created_at` is when
a request finished), with the event id as the tie-break. The model term keeps side calls such
as a title on a small model out of the conversation, and `COALESCE` covers rows from before
migration 61, which have no requested model. The other session sources (the fallbacks of
`session_extract.go`) can join interleaved conversations, so their rows are no chain.

For the chained row n:

- With no predecessor: `read = 0`.
- Otherwise `read = P(n-1)` when both hold: `start(n) - created_at(n-1) <= 300 s` and
  `P(n) >= P(n-1)`.
- Otherwise `read = 0`: the prompt shrank (a compaction, or a restart from a summary when the
  context window was full) or the TTL expired. The TTL is the constant
  `usage.CompareTTL`, not a setting.

**The window runs over the whole chain, not over the filtered rows.** A predecessor outside the
page, or outside the time range within the bound below, still counts; the filter
(`usageWhere`) only decides which rows are returned and summed. `usage.Store.CompareTokenSums(q, groupBy)` computes it with window
functions (`LAG` over the chain partition) in SQL, and a Go mirror in the memory store
(`usage.CompareSplit`) applies the same rule. Migration 124 adds
`idx_usage_events_session` on `usage_events(session_id, created_at)` for it. It returns
`CompareBucket`s per key and per long-context tier: input, cache read, cache write and output
sums, the number of token-metered rows and the number whose split was estimated. The key is
the row id (`CompareGroupByEvent`) for a page of rows, or the group value for a group.

**The chain read is bounded in time.** When the query has a lower `created_at` bound (the
range's start or the custom "from" time, whichever is later), the chain read takes only the
chain rows that finished at or after that bound minus `usage.CompareChainLookback`, which is
`CompareTTL` plus `usage.CompareLatencyMargin` (1 h); `usage.CompareChainFrom(q)` computes it,
and the SQL and memory stores apply the same bound. The session index then reads a range of
each touched session instead of its whole history. The bound is exact for every request that
ran at most an hour: such a row finished at or after the filter's bound, so it started no
earlier than an hour before it, and a predecessor that finished more than the TTL before
that start only ever yields a read of 0. The two cases it can change are listed under the
limits below. A query without a lower bound (the "all" range without a custom "from") reads
every chain row of the sessions it touches, so an all-time view scales with the table. On
SQLite the chain scan tests `account_id` through an expression (`dialect.unindexedExpr`)
that keeps the statistics-free planner off the account index; Postgres plans from
statistics and tests the plain column.

**Pricing.** The portal layer prices each bucket with `Price.CostUSDTier(Tokens{Input, Output,
CacheRead, CacheWrite}, long)`. The tier is per row (`pricing.LongContext`, a prompt above
200000 tokens), so summing never moves a request across the boundary. A cache price of 0
falls back to the input price, so an OpenAI target never charges writes and reads are billed
as input when the table has no read price. Values are USD; the portal converts them with
`currency_usd_per_eur`, and shows `$` without a factor.

**Fields.** A row and a group carry `compare_cost_usd` and `compare_cost_estimated`, both
`omitempty`. An absent `compare_cost_usd` means no value: an image or audio row, or a group of
only such rows, has none. A token-metered row with zero tokens has `0`. A group's value is the
sum of its rows' values at every group level, because rows and groups come from one
computation.

**Failure and filters.** The compare read is best-effort: a failed read is logged and the page
still answers, without compare values. The row-level read ignores the owner-name filter,
because it is restricted to the page's row ids, which already pin the filter; the list matches
the owner against the user id or, in the all-users scope, the display name, and the compare
read would match only the user id. The group read matches the owner against the user id, as
the group aggregate does, so the query is passed unchanged.

**The model list.** `GET /api/portal/pricing/models` (`gateway:use`) returns `{data: [{id,
has_cache_read, has_cache_write, input_per_mtok, output_per_mtok, cache_read_per_mtok,
cache_write_per_mtok}]}`: the effective table's models with a usable price, admin overrides
included, sorted by id. The prices are effective USD per 1M tokens; a cache price of 0 is
reported as the input price. An entry priced 0/0 is left out, as `Lookup` treats it as unpriced.
Ids are listed as the table stores them, including provider-prefixed ones (`gemini/...`) and
override names absent from the snapshot. The portal picks one in a searchable select above the
Activity list ("Off" by default) and stores the choice as the preference
`activity.compareModel`; a stored model the table no longer holds falls back to Off, as does a
400 `usage.compare_model_unknown` on the list, on a group level or on the background refetch
after a live update. An override priced 0/0 is refused with that 400 too, as the list leaves
it out.

**The cell.** The column sits next to the cost column and only shows while a model is chosen.
An estimated value carries `≈`. The tooltip shows the model id, its four prices (input,
output, cache read, cache write per 1M tokens, from the model list), the note that the
prices are per 1M tokens from the price table, and, for an estimate, the note that the cache
split was estimated from the session. The per-row token split is not shown. A saved column
order puts the new column after its preceding catalogue column: `reconcileOrder` inserts a
column new to the catalogue there instead of at the end, for every table that uses
`useColumnSettings`; a new column with no preceding catalogue column (the first in the
catalogue) goes to the front. When the model list fails to load, the picker still shows the
active model under its id, with "Off" to turn it off.

**Limits of the estimate.**

- Codex and OpenAI rows have no `agent_id` (it is read only on `/v1/messages`), so their chains
  do not separate sub-agents; parallel sub-agents of Claude Code that share an `agent_id` look
  like one chain.
- Requests of one chain that overlap in time count as a continuation, and so does a branch (an
  edit, then a retry).
- A compaction that leaves the prompt as long as before, or longer, is not seen.
- An API cache breakpoint short of the prompt's end would cache less, and the model assumes the
  API caches automatically to the end of each prompt, as Claude Code places its breakpoint.
- A row in no chain (no session id, an unreliable session source, a failed request without
  usage) is priced as plain input, since nothing indicates the client would have used a
  prompt cache. For a request that would have hit an API cache this overstates the API cost,
  and so the savings.
- The time bound changes a value in two cases: a request that ran longer than
  `CompareLatencyMargin` (1 h) reads 0 instead of its predecessor's prompt, and of
  overlapping requests that straddle the cutoff, an earlier-starting but later-finishing row
  can stand in for a predecessor left out (the overlap limit above). An all-time view is
  unbounded and its compare read grows with the table: on a synthetic 1.35M-row table it took
  about 3.5 s on Postgres and 10 s on SQLite, against about 0.5 s and 1.1 s for the last 30
  days.
- The comparison can disclose one figure the viewer cannot otherwise see. Chains are
  partitioned by user, not by what the viewer may see: where a project membership widens the
  view (a member sees the other members' rows of that project), a visible row's predecessor
  can be the same user's row in the same session under a token of another project, which the
  viewer does not see. Its prompt is the visible row's simulated cache read, and from the
  value, the row's own tokens and the per-1M prices in the tooltip the viewer can work out
  that hidden request's prompt size. It needs one conversation that switches between tokens
  of different projects within the TTL, and it is one integer.
- A list price is not an invoice: batch pricing, discounts and credits are not modelled.

## 8.5 Observability: tracing and logs

### 8.5.1 OpenTelemetry tracing

`internal/tracing` (`tracing.go`) owns the gateway's opt-in `TracerProvider`. It is
**off by default**: a `dynamicSampler` (`sampler.go`) wraps a
`ParentBased(TraceIDRatioBased(ratio))` sampler behind a live on/off switch, and
disabled means every span is dropped before it does any work (no attributes, no
processor, no export) — the default-fast posture. `Setup` installs the provider as
the OTel global and adds an OTLP-HTTP exporter only when
`OP_AI_GATEWAY_OTLP_ENDPOINT` is set; `OP_AI_GATEWAY_TRACING_ENABLED` (default
false) and `OP_AI_GATEWAY_TRACING_SAMPLE_RATIO` (default 1.0) control the runtime
state, and `/api/system/tracing` (GET/PUT, system scope) flips the master switch
live, no restart. `Start` resolves the tracer via a single atomic-pointer load
(rather than a package-global `otel.Tracer` lookup per span) to keep the disabled
hot path cheap.

Every sampled span is **also** mirrored into the shared log ring
(`logprocessor.go`, `newLogSpanProcessor`) at a custom level, `LevelTrace`
(`slog.LevelDebug - 4`), so an operator can see per-method span lines in the same
portal Logs view without a separate trace backend — gated by the live log level, so
setting it to anything above trace makes the mirror a no-op.

Per-method tracing decorators are **generated**, not hand-written
(`generate.go`, `go generate ./internal/tracing/...`, using
[gowrap](https://github.com/hexdigest/gowrap), a dev-time-only MIT tool):
`internal/routing.Store` is decorated via the package-local OTel template
(`routingstore_gen.go`); `account.API` and `portal.API` are decorated via a
separate **OTel-global** template so the generated file lives inside the
`account`/`portal` package itself and calls `otel.Tracer(...)` directly — avoiding
an import cycle, since `portal` already imports `provider`, which imports
`internal/tracing`.

### 8.5.2 Structured logs

`internal/logbuffer` (`logbuffer.go`) is a bounded in-memory ring
(`OP_AI_GATEWAY_LOG_BUFFER_SIZE`, default 5000) plus an SSE-style fan-out and a
live, runtime-adjustable `slog.LevelVar` (`OP_AI_GATEWAY_LOG_LEVEL`, default
`info`; the live level is also changeable via `PUT /api/system/logs/level` without a
restart). One `*Buffer` backs three sinks simultaneously:

- The process's default `slog` handler (`Buffer.Handler`) — tees every record to
  stderr **and** appends it to the ring.
- A `log.SetOutput` bridge (`NewLogWriter`) that captures legacy `log.Printf` call
  sites as Info-level ring records.
- `GET /api/system/logs` (ring snapshot) and `GET /api/system/logs/events` (SSE:
  a `snapshot` frame on connect, a `record` frame per live append, a 25s
  heartbeat) — the portal's Logs view.

A hard invariant, enforced by construction rather than by filtering: the bearer/
agent token is **never** placed into a log `Record` — call sites only ever attach
attributes that are already known token-free, so the buffer itself has nothing to
redact. Records also carry the active OTel trace/span id when one is present, so a
log line and its mirrored trace span can be correlated.

## 8.6 Audio performance benchmarks

A speech (TTS) or transcription (ASR) model has no token throughput, so the text
benchmark's figures mean nothing for it. The audio benchmark (#340,
[ADR-093](../09-architecture-decisions.md#adr-093--audio-benchmarks-mirror-the-text-modes-a-real-time-threshold-and-a-concurrency-ceiling))
measures what decides whether a voice pipeline keeps up: **real-time throughput**
(seconds of audio produced or transcribed per wall second, `rate_x`), **time to
first output** (first audio of a synthesis, first text of a transcription), the
**cold start**, and **how many concurrent streams a host keeps above real time**.
Orchestration is `internal/gateway/benchmark_audio.go`; the four single
measurements, on an injectable clock, are `internal/gateway/benchmark_audio_measure.go`.

**No new mode: the text modes apply.** `POST …/benchmark?mode=speed|capacity|both`
on a mapping, application or server runs the audio measurement on each **audio
target** and the text measurement on every other mapping, with the same buttons,
reservation, idle gate, SSE progress and history
([HTTP API Surface](../reference/api-surface.md#benchmark-load-and-context-probe-runs)).
A mapping is an audio target when its effective flavors serve audio only (no text
flavor, not images-only — a chat model that also speaks or transcribes keeps its
text benchmark, `AudioTargetFlavors`) and its capability rows give it the TTS or ASR
role (`routing.DeriveRole`; a mapping with both is measured as the transcriber it is
grouped as). A clone model needs a cached preset voice; an audio-only mapping that
cannot be measured yet (no speech or transcription verdict, a clone without a
preset) is skipped, and a scope with nothing else answers
`409 benchmark.speech_unavailable`. The separate `speech` mode (the byte-rate
benchmark, ADR-068) is unchanged. Every measurement goes **straight to its target**
through the provider's native relay, never through routing: the run holds the
server's reservation, which keeps routed requests away.

**What one measurement is** (`audioCallFor`, decided once per target and run):

| Target | Request | `rate_x` | Time to first output |
|---|---|---|---|
| TTS, `speech_streaming` yes | One streamed synthesis of a fixed English passage (~55 words, ~20 s of speech, no digits or names) | decoded PCM ÷ the cached output byte rate, over the time from the first `speech.audio.delta` to the end — the production speed once audio flows, which is what decides whether playback stutters | first `speech.audio.delta` |
| TTS, not streaming | One non-streamed synthesis of the passage | audio ÷ wall time | first response byte |
| ASR, `transcription_streaming` yes, live route served | The bundled clip sent **unpaced** over the live endpoint | audio ÷ wall time | first frame carrying transcript text (a delta or a partial) before the final one |
| ASR, otherwise | One buffered transcription of the bundled clip | audio ÷ wall time | the whole answer (its text is usable only whole) |

A streamed synthesis counts only as a whole stream: `speech.audio.done` then `[DONE]`, or, for
an `sglang_omni` target (which writes no `[DONE]`, and is asked for `response_format: pcm`
because it refuses a stream in its default `wav`), a body that closes cleanly after
`speech.audio.done`. It needs the mapping's output byte rate; when none is cached the
speech benchmark measures and caches it (writing its own `speech` history row) — in a
speed part before the stop-all when the run stops the server's models, else after the
cold pass (**speed**, below).
A clone model synthesizes with its preset voice. A live measurement is taken only
through a provider that relays a full-duplex body and, on an agent, only when the
agent declared `fullduplex_proxy`.

**The bundled clip** (`internal/benchaudio`) is six sentences of the
**Thorsten-Voice** dataset (German, single speaker, **CC0 1.0**;
`Thorsten-Voice/TV-44kHz-Full`, subset `TV-2022.10-Neutral`), joined with 0.35 s
pauses into one ≈ 22.9 s clip, stored as 16 kHz mono 16-bit PCM WAV and embedded
with `go:embed`, with its transcript and a `SOURCE.md` naming the recordings. It is
embedded rather than synthesized or fetched, so every run of every gateway
transcribes the same audio — an ASR rate is comparable only over a fixed input —
and a benchmark needs no network and no TTS model. The request states
`language=de`, so language detection is not part of the measurement. `WAV()` and
`PCM()` hand out copies; a test pins the clip by SHA-256, and `.gitattributes`
keeps the binary out of line-ending conversion. The data asset is recorded in
[Licensing](licensing.md).

**speed** — the text benchmark's cold-start technique: `ensureColdLoad` (the same
stop-all, temporary unpin and override lease, [Agent-Managed Model Runtime
§11.10](agent-runtime-manager.md#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)),
a cold pass, then a warm pass of the same measurement. The warm pass is the
result; the cold pass is its warm-up. `load_time_ms` = the cold pass's time to
first output minus the warm pass's, recorded only when the cold start was
confirmed and the cold pass was the slower — unknown, never bogus, exactly the text
rule — and stored in the mapping's existing `load_time_ms`. When the stop-all wrote
the target's own `force_stopped`, or an earlier target's stop-all wrote and cleared
it, the cold pass rides out the router's `503` until the clear reaches the agent. A missing byte rate is learned before the stop-all when
the run stops the server's models, so a speech benchmark that fails stops nothing; a
run that does not stop takes the cold pass first, timed to its first audio without
counting audio, and learns the rate after it, so its own synthesis cannot warm the
target it is about to judge cold.

**capacity** — the concurrency ramp. Level k = 1, 2, 3, … runs k measurements at
once; a level is **good** when its slowest stream's rate reaches
`OP_AI_GATEWAY_AUDIO_REALTIME_MIN_FACTOR` (default 1.2, a 20 % margin over real
time), counted from the send, so a stream its process held back behind the others
is slower by exactly that wait. For a streamed synthesis, whose rate runs only from
its first audio, the wait for first audio beyond the lone stream's is counted as
production time (`audioRampRate`), so a process that serves the level's streams one
after another is not read as fast as a lone stream. A replicable target on an agent
known to declare `runtime_instances` is ramped **one instance per stream**: level k
first ensures instance k−1 through the agent's ensure route (`m`, `m#1`, …, which
starts a burst instance only into free room) and sends its k streams to instances
0 … k−1. A replicable spec whose agent is **not** known to run instances — not
heard from since the gateway started, or without `runtime_instances` — is refused
before any stream (`audioRampShapeKnown`): the scaler reads a replicable spec's
`performance` result as a ceiling on its instance count, and a ramp inside one
process would store that process's stream count as that ceiling. Any other target —
a spec that is not replicable, a direct application — gets its k streams on its one
process, the same "concurrency inside one process" a text capacity run measures
(audio.cpp serializes, so that normally yields 1). Every process a level adds gets
one warm-up first, so a start is not part of its rate. The ramp stops, and stores **why**:

| Stop reason (`audio_concurrency_limit`) | When | What the count means |
|---|---|---|
| `performance` | the first level whose slowest stream is below the threshold | a **measured ceiling**: the last good level, `0` when not even one stream is real-time |
| `resources` | the agent refused an instance for lack of room (`runtime.instance_no_capacity` or `runtime.instance_demand_unknown`, decided by code), at the ensure or at a stream | a **lower bound**: the room its neighbours held at that moment |
| `cap` | level k reached `OP_AI_GATEWAY_AUDIO_CONCURRENCY_MAX` (default 8) or, by instance, the spec's `max_instances` or 64 instances | a **lower bound** |

Any other failure fails the ramp, which then stores no pair: it established no
reason to stop, and a partial count would read as a lower bound it never found.
Only a `performance` stop is a ceiling the scaler honours (ADR-092). The ramp
writes no override of its own: the instances it starts are ordinary burst instances
afterwards and idle out. Before ramping by instance it ensures the spec's protected
instances (lowest first), so no level is measured while one of them still loads
beside the measured process; in a both run that held the spec as one process for
its speed part, it makes the spec replicable again first and holds it as one
process again afterwards while a later target may still stop the server's models.
A restore that was not written is followed by a fresh read of the spec: one an
operator gave a fixed listen port meanwhile stays one process, and the ramp ends at
once, before any ensure, with an error naming the port and no stored pair.

**both** — speed, then capacity, so the ramp's write comes last and
`metrics_source` ends `capacity`, as a text both run's does. The measurement is
prepared once and shared; a failed preparation fails both parts with one error.

**Storage on the mapping, like the text metrics.** Each part writes its figures
through `UpdateMappingAudioMetrics` under the mapping's `metrics_locked` guard (a
locked mapping keeps its figures), stamping `metrics_source` (`benchmark` for a
speed part, `capacity` for a ramp) and `metrics_updated_at` like the text writers
plus `audio_metrics_updated_at` (migration 101, [Data Model](../reference/data-model.md)):
the speed part `audio_rate_x`, `audio_ttfa_ms` (the time to first audio or text)
and a confirmed `load_time_ms`; the ramp the pair `audio_realtime_concurrency` +
`audio_concurrency_limit`, **always written together** — the limit is what marks a
ramp result, so a count is read only beside its limit and a measured 0 counts
(`RampMeasured`, `ValidateAudioMetrics` refuses a non-finite or negative rate and
an unknown limit, wrapping `routing.ErrAudioMetricsInvalid`). Routing and the
scaler read them from the mapping, so they apply whether or not the model is
loaded. A load time written for a replicable spec pushes the server's runtime
config, because the effective idle timeout is derived from it
([Agent-Managed Model Runtime §11.11](agent-runtime-manager.md#1111-instances-in-the-portal-and-the-effective-idle-timeout)).
The pair describes the spec's shape when it was measured — instances of a replicable
spec, streams inside one process otherwise — so an operator's launch-spec write that
turns `replicable` on or off clears it back to unknown
(`ClearMappingAudioConcurrency`, under the same `metrics_locked` guard; the
benchmark's own replicable holds and restores do not). That also re-arms the
automatic run below.

**History: two kinds, mirroring the text `speed`/`capacity` kinds.** Each part
appends one `model_mapping_benchmarks` row, on success and failure alike:
`kind = "audio"` for a speed part (`ttft_ms`, `wall_ms`, `rtf`, `load_time_ms` in
their columns, and `{"audio_rate_x": …}` as JSON in `capacity_curve`) and
`kind = "audio_capacity"` for a ramp (`{"audio_realtime_concurrency": …, "audio_concurrency_limit": …, "audio_curve": [{"k": …, "min_rate_x": …, "mean_rate_x": …}, …]}` in
`capacity_curve`). The payload types are `routing.AudioSpeedHistory` and
`routing.AudioCapacityHistory`, the one definition the gateway writes and the
portal decodes. The run's live result carries `audio_rate_x`, `audio_ttft_ms`,
`audio_load_time_ms` and the ramp's pair (`BenchmarkResult`, whose `MarshalJSON`
serves a measured 0 count whenever its limit is set); the portal's benchmark panel
shows an audio result line and the audio history rows.

**Scheduler.** The per-application scheduled run is a speed run, and it classifies
each mapping as a manual speed run does, so audio mappings take part (their speed
measured as audio); a mapping that could be measured neither way is skipped rather
than failing unattended every interval. A scheduled run stops nothing: its cold
start is confirmed only when the server is found quiet.

**One automatic first run.** The app-health loop asks `TriggerAudioBenchmark` about
an audio mapping that still lacks what the run measures (`AudioAutoRunWanted`: no
audio metrics at all, or — for a replicable spec — no ramp result, so a measured 0
never asks again) and that is active and unlocked. The trigger starts one `both` run
with no principal and no stop-all, only on an idle server, at most **once per
mapping and replicable value of its spec per gateway process**: a run that fails
does not start again every tick, while a spec made replicable (or not) since, whose
ramp result the portal cleared, is measured again without a restart. A replicable
spec on an agent without `runtime_instances` gets its speed part only: its ramp is
refused (above) and the run records that error.
It answers *settled* — the loop stops asking — for a mapping whose run was started
already or that is no audio target for what it is (a chat model, images-only, a
clone without a preset; a changed voices list asks again), and *deferred* — asked on
a later tick, the one run not used up — when a read failed, no verdict has arrived
yet, the agent has not declared its features since the gateway started (whether a
replicable spec is ramped by instance depends on them), or the server is busy. Normally
this measures a model right after the operator sets it up, before real use.

## 8.7 Configuration reference

| Env var | Default | Effect |
|---|---|---|
| `OP_AGENT_INTERVAL` | `1s` (floor 250ms) | ServerAgent telemetry cadence |
| `OP_AGENT_SYSTEM_REPORT_INTERVAL` | `30m` (floor 1m) | ServerAgent hardware-inventory re-send cadence |
| `OP_AGENT_TRANSPORT` | `websocket` | `post` or `websocket` |
| `OP_AGENT_METRICS_URL` | unset | Optional **agent-wide, single-target** inference `/metrics` scrape (§8.2.6); coexists with, and is independent of, the per-`server_agent`-child probe driven by each managed spec's own resolved `metrics_path` ([Agent-Managed Model Runtime §3.4](agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation)) |
| `OP_AGENT_MODEL_STATUS_URL` / `_FORMAT` | unset / `auto` | Optional loaded-model poll target + response shape |
| `OP_AGENT_POWERCAP_ROOT` | unset (`/sys/class/powercap` on Linux) | Powercap root the RAPL collector reads (a Proxmox hostpower virtiofs mount in a guest; a drive root on Windows); ignored on macOS |
| `OP_AGENT_HOSTPOWER_URL` | unset (off) | Hostpower HTTP endpoint on the Proxmox host (`http://<host>:9873`) the guest reads its CPU power share from; no token means MAC mode |
| `OP_AGENT_HOSTPOWER_TOKEN` | unset (MAC mode) | Per-VM token for the hostpower endpoint (token mode); secret, never logged |
| `OP_AGENT_HOSTPOWER_TLS_FINGERPRINT` | unset (no pin) | SHA-256 fingerprint of the hostpower endpoint's TLS certificate; with an `https://` URL the guest accepts only that certificate (fails closed with `http://` or an invalid value) |
| `OP_AGENT_HELPER_SOCKET` | `/run/op-agent-helper/agent.sock` on Linux, else empty | Unix socket of the root `server-agent helper` an unprivileged Linux agent reads RAPL counters and memory modules from; `off` disables it; ignored (with a warning) off Linux |
| `OP_AGENT_LHM_URL` | unset | LibreHardwareMonitor `/data.json` URL (Windows power/temp; Linux fallback) |
| `OP_AI_GATEWAY_TELEMETRY_RETENTION_HOURS` | 168 (7d) | `server_telemetry_samples` retention |
| `OP_AI_GATEWAY_AVAILABILITY_RETENTION_HOURS` | 720 (30d) | `server_availability_samples` retention |
| `OP_AI_GATEWAY_AGENT_PRESENCE_TIMEOUT_SECONDS` | 15 | System-wide default agent-presence freshness window (per-server override possible) |
| `OP_AI_GATEWAY_ENERGY_RECONCILE_INTERVAL_SECONDS` | 15 | Energy-reconciler tick period |
| `OP_AI_GATEWAY_ENERGY_SETTLE_SECONDS` | 10 | How long a request window must have finished before it is eligible for pricing |
| `OP_AI_GATEWAY_ENERGY_IDLE_WINDOW_SECONDS` | 3600 | `idleTracker` rolling-minimum window |
| `OP_AI_GATEWAY_TRACING_ENABLED` | false | Master tracing on/off (also runtime-toggleable) |
| `OP_AI_GATEWAY_TRACING_SAMPLE_RATIO` | 1.0 | `TraceIDRatioBased` sample ratio when enabled |
| `OP_AI_GATEWAY_OTLP_ENDPOINT` | unset | OTLP-HTTP exporter target; unset = logbuffer mirror only |
| `OP_AI_GATEWAY_LOG_LEVEL` | `info` | Initial live log level (`trace`\|`debug`\|`info`\|`warn`\|`error`) |
| `OP_AI_GATEWAY_LOG_BUFFER_SIZE` | 5000 | Log ring capacity |
| `OP_AI_GATEWAY_AUDIO_REALTIME_MIN_FACTOR` | 1.2 | Rate (× real time) an audio ramp level's slowest stream must reach to be good (§8.6) |
| `OP_AI_GATEWAY_AUDIO_CONCURRENCY_MAX` | 8 | Highest level the audio concurrency ramp measures (§8.6) |

## 8.8 Cross-references

- Agent-token issuance, scoping, and the mesh-vs-public transport gate:
  [Security, Auth & RBAC](security-auth-rbac.md).
- Live-routing use of the telemetry-derived scoring inputs (`cpu_load`, `ram_*`,
  `vram_*`, benchmarked throughput): the routing & scoring chapter.
- Opt-in encrypted request/response payload capture (a separate consent gate from
  everything in this chapter): the capture chapter.
- TLS certificate distribution fields carried alongside telemetry
  (`CertFingerprint`/`CertMode`/`ProxyRoutes`): the certificates & mTLS chapter.
- The `capabilities` and `runtimes` sample keys in context — what fills them,
  the volatile status registry they feed, and the live SSE stream on top:
  [Agent-Managed Model Runtime](agent-runtime-manager.md).

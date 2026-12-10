// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command server-agent collects host + GPU (+ optional inference-scrape)
// performance metrics and POSTs them to the gateway's telemetry endpoint on an
// interval, authenticating with a per-server bearer agent token.
//
// The server identity is derived from the token by the gateway; it is never
// sent in the body and never logged.
package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/agent"
	"op-ai-server-agent/internal/agentkey"
	"op-ai-server-agent/internal/certinstall"
	"op-ai-server-agent/internal/client"
	"op-ai-server-agent/internal/collector"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/helper"
	"op-ai-server-agent/internal/hostpower"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/installhelper"
	"op-ai-server-agent/internal/mirror/forward"
	"op-ai-server-agent/internal/mirror/serve"
	"op-ai-server-agent/internal/mirrorsetup"
	"op-ai-server-agent/internal/proxy"
	"op-ai-server-agent/internal/storage"
	"op-ai-server-agent/internal/transfer"
	goruntime "runtime"
	"slices"

	// runtimectl is internal/runtime. main.go also imports the stdlib
	// "runtime" package (as goruntime, for runtime.GOOS), so the alias
	// avoids a local collision, as at every other import site in this
	// module (internal/agent/agent.go uses runtime.GOOS/runtime.GOARCH too).
	runtimectl "op-ai-server-agent/internal/runtime"
	"op-ai-server-agent/internal/trust"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

func main() {
	if code, ok := runSubcommand(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); ok {
		os.Exit(code)
	}

	cfg, err := config.Load(os.Args[1:], os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "server-agent: %v\n", err)
		os.Exit(2)
	}

	// -v/verbose lowers the log level to Debug; otherwise Info. All packages log
	// through the default slog logger.
	slog.SetDefault(newLogger(cfg.Verbose))
	for _, w := range cfg.Warnings {
		slog.Warn("config: " + w)
	}
	trustStore, err := trust.New(trust.Options{
		CAFile:      cfg.CAFile,
		CertDir:     cfg.CertDir,
		CACacheFile: cfg.CACacheFile,
		CAPEM:       cfg.CAPEM,
		TLSInsecure: cfg.TLSInsecure,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "server-agent: initialize gateway trust: %v\n", err)
		os.Exit(2)
	}

	host := collector.NewHostCollector()
	gpus := collector.DetectGPUCollectors()

	var scraper collector.Scraper
	if cfg.MetricsURL != "" {
		scraper = collector.NewScraper(cfg.MetricsURL, &http.Client{Timeout: 5 * time.Second})
	}

	var loaded collector.LoadedModelLister
	if cfg.ModelStatusURL != "" {
		loaded = collector.NewLoadedModelLister(cfg.ModelStatusURL, cfg.ModelStatusFormat, &http.Client{Timeout: 5 * time.Second})
	}

	// DetectPowerAndTempCollectors (not the two Detect*Collector calls
	// separately) so that, when LHMURL is configured, the power and temp
	// collectors share one lhmSource and issue a single LHM /data.json
	// GET+parse per telemetry cycle instead of two (SA-6).
	power, temp := collector.DetectPowerAndTempCollectors(powerConfig(cfg))

	// certInstaller is always constructed, even with cert_mode=off: Sync and
	// Report both no-op internally for that mode (no HTTP call, no disk
	// touch), so this is never conditional on the mode -- only the config's
	// own resolved cert_mode/cert_dir/cert_reload_command decide what it
	// actually does.
	certInstaller := certinstall.New(cfg.GatewayURL, cfg.Token, trustStore.HTTPClient(30*time.Second), cfg.CertDir, cfg.CertReloadCommand, cfg.CertMode)
	var trustRefresher *trust.Refresher
	if shouldRefreshGatewayTrust(cfg) {
		trustRefresher = trust.NewRefresher(cfg.GatewayURL, cfg.Token, trustStore.HTTPClient(30*time.Second), trustStore)
	}

	// deps collects every optional capability into one agent.Deps value so the
	// transport switch below only ever needs to fill in Poster; trustRefresher
	// is assigned to TrustSync ONLY inside this nil check, never unconditionally,
	// which is what keeps TrustSync a genuine nil interface (never a non-nil
	// interface wrapping a nil *trust.Refresher) when gateway-trust refresh is
	// not configured -- see NewFromDeps's and New's docs on the
	// typed-nil-interface trap this avoids.
	deps := agent.Deps{Host: host, GPUs: gpus, Scraper: scraper, Loaded: loaded, Power: power, Temp: temp, Disks: collector.NewDiskCollector(), CertSync: certInstaller}
	if trustRefresher != nil {
		deps.TrustSync = trustRefresher
	}

	// cert_mode=proxy: stand up the agent-side TLS-terminating reverse proxy and
	// hand the agent a driver it exercises on the certificate-poll cadence
	// (fetch gateway routes -> resolve against local -> apply; reload the leaf
	// after a real install). off/files leave deps.ProxyDriver nil. The Manager
	// binds each listener to the agent's own mesh address derived from the
	// installed leaf's SAN -- New's empty host selects that derivation, never
	// all interfaces (the agent has no other explicit mesh-IP source, and the
	// leaf is exactly the identity the proxy terminates).
	//
	// proxyManager is declared OUTSIDE the block (nil in every other cert
	// mode) because it has to outlive it: the runtime driver constructed
	// further down is what resolves the in-process router upstream, and the
	// two are wired together only once both exist.
	var proxyManager *proxy.Manager
	if cfg.CertMode == config.CertModeProxy {
		proxyManager = proxy.New(cfg.CertDir, "")
		defer proxyManager.Close()
		routesClient := proxy.NewRoutesClient(cfg.GatewayURL, cfg.Token, trustStore.HTTPClient(30*time.Second))
		deps.ProxyDriver = proxy.NewDriver(proxyManager, routesClient, proxyRoutes(cfg.CertProxyRoutes), cfg.CertProxyRoutesMode)
	}

	switch cfg.Transport {
	case config.TransportWebSocket:
		ws, err := client.NewWSSender(cfg.GatewayURL, cfg.Token, trustStore.HTTPClient(0))
		if err != nil {
			fmt.Fprintf(os.Stderr, "server-agent: %v\n", err)
			os.Exit(2) //nolint:gocritic // exitAfterDefer: process is exiting; the fresh proxy manager holds no bound routes yet, defer cleanup is moot
		}
		defer ws.Close()
		deps.Poster = ws
	default:
		deps.Poster = client.New(cfg.GatewayURL, cfg.Token, trustStore.HTTPClient(10*time.Second))
	}

	// Agent-managed model runtime (Task 18, design spec §9). Fix round 1,
	// I3: the manager/source/driver are constructed UNCONDITIONALLY now --
	// feature negotiation (whether runtime_manager is active for THIS
	// agent<->gateway pair) is decided, and continuously re-decided, by the
	// Driver's own Sync (its featureActive re-check on every call), never
	// by a one-shot startup probe. The earlier version blocked startup on a
	// synchronous features fetch and froze "inactive" for the whole
	// process on any transient failure (gateway down/restarting/
	// mid-rollout, or simply a POST-transport agent that will never use
	// the feature paying up to 30s of the SAME timeout regardless); cert
	// and trust sync already self-heal on their own tickers, and this
	// feature now does too. cfg.RuntimeSource/RuntimeConfigPath pairing is
	// already guaranteed valid at this point: config.Load already ran
	// cfg.Validate and this process would have exited at startup
	// otherwise.
	featuresClient := runtimectl.NewFeaturesClient(cfg.GatewayURL, cfg.Token, trustStore.HTTPClient(30*time.Second))
	// The install ledger records every package this agent installed; it
	// lives in the agent's state directory (Validate keeps it out of the
	// install/storage dirs). A corrupt file is an empty ledger. It is opened
	// before the local policy because, under runtime_allow_installed_binaries,
	// the policy verifies installed binaries against it.
	var ledger *install.Ledger
	if cfg.InstallConfigured() {
		ledger = install.OpenLedger(cfg.InstallLedgerPath(), ledgerDirs(cfg),
			func(format string, args ...any) { slog.Warn(fmt.Sprintf(format, args...)) })
	}
	// The binary inventory lists (and, verified, probes) the ledger's
	// executable files under exactly the condition the local policy may
	// permit them: the same installedBinaryVerifier decision.
	if installedBinaryVerifier(cfg, ledger) != nil {
		deps.InstalledBinaries = ledger
	}
	localPolicy := runtimectl.LocalPolicy{
		AllowedBinaries:   cfg.RuntimeAllowedBinaries,
		AllowedDirs:       cfg.RuntimeAllowedDirs,
		AllowedLogDirs:    cfg.RuntimeAllowedLogDirs,
		AllowBinaryDirs:   cfg.RuntimeAllowBinaryDirs,
		InstalledBinaries: installedBinaryVerifier(cfg, ledger),
		WSL: runtimectl.WSLPolicy{
			Exe:  cfg.RuntimeWSLExe,
			User: cfg.RuntimeWSLUser,
		},
	}
	// The helper clients of the WSL install roots, shared by the installer and
	// the mirror client (both address the same helpers).
	wslTargets := wslInstallTargets(cfg)
	// The mirror client (mirror_client, a local opt-in): the forwarder, the
	// user config and the mirror environment. Built before the runtime
	// manager and the installer, whose children and scripts get its
	// environment (EnvFor, per target; it never blocks). It serves once the
	// agent runs (Start below) and follows the transfer document's mirror
	// section as a transfer consumer.
	var mirrorClient *forward.Client
	if cfg.MirrorClientEnabled() {
		mirrorClient = newMirrorClient(cfg, goruntime.GOOS, trustStore, wslTargets)
	}
	// The GPU vendor comes from the SAME detection the telemetry collectors
	// use (gpus, above): DetectGPUCollectors probes nvidia-smi, then
	// rocm-smi, then Apple's ioreg, in that fixed order and keeps whichever
	// reports Available(). It selects which visibility variable a
	// set_visible_devices spec's child receives. A host with none of them
	// yields GPUVendorNone, which makes that option a documented no-op
	// rather than an error -- the same "hardware capability, not a
	// negotiated feature" posture as the measurer below.
	mgr := runtimectl.NewManager(runtimectl.ManagerOptions{
		Policy:     localPolicy,
		Getenv:     os.Getenv,
		GPUVendor:  runtimeGPUVendor(gpus),
		GPUVendors: runtimeGPUVendors(gpus),
		// The mirror environment a child gets as defaults (nil: no mirror).
		MirrorEnv: mirrorEnvHook(mirrorClient),
		// Managed-process output retention (T3). Operator-owned, exactly
		// like the allowlists above: how much of this host's memory goes to
		// remembering what the models printed is the operator's call, and
		// the gateway can never raise it. Zero means the documented default.
		LogBufferBytes:      cfg.RuntimeLogBufferBytes,
		LogBufferTotalBytes: cfg.RuntimeLogBufferTotalBytes,
		// Whose document the launch specs are, which decides one thing only:
		// whether the resolved launch command the log stream reports masks the
		// spec's env VALUES. In file mode they are the operator's own and the
		// upward report already withholds them from the gateway, so the
		// reported command withholds them too. The same source that selects
		// the Source below selects this, read here rather than derived from
		// the Source object so the two can never disagree.
		SpecsFromLocalFile: cfg.RuntimeSource == config.RuntimeSourceFile,
		// Where the config files a spec asks for are written. Operator-owned
		// like the allowlists: the gateway supplies a file's name and content,
		// never the directory it lands in.
		ConfigFilesDir: cfg.ConfigFilesDir,
		// Room held back from each GPU's auto-detected VRAM budget.
		// Operator-owned (OP_AGENT_VRAM_HEADROOM_MB), never gateway-supplied;
		// it never touches a budget the operator configured explicitly.
		VRAMHeadroomMB: cfg.VRAMHeadroomMB,
		// Live-available host RAM held back from the host-RAM admission pool.
		// Operator-owned (OP_AGENT_HOST_RAM_RESERVE_MB, default 2048), never
		// gateway-supplied.
		HostRAMReserveMB: cfg.HostRAMReserveMB,
		// Conservative first-start host-RAM guess for a spec of unknown RAM demand,
		// so its cold start is admitted against the pool instead of starting blind.
		// Operator-owned (OP_AGENT_RAM_BOOTSTRAP_GUESS_MB, default 4096), never
		// gateway-supplied.
		RAMBootstrapGuessMB: cfg.RAMBootstrapGuessMB,
		// How long after a model was last used it stays off the eviction victim
		// list, so a bursty pipeline is not broken by a start that needs room.
		// Operator-owned (OP_AGENT_EVICTION_GRACE_SECONDS, default 30, 0 = off),
		// never gateway-supplied. config.Load bounds it, so the multiplication
		// cannot overflow a Duration.
		EvictionGrace: time.Duration(cfg.EvictionGraceSeconds) * time.Second,
		// The WSL execution mode's configuration (#381), the same wsl.exe
		// and user the policy above permits wsl specs with: the manager
		// launches, stops and sweeps with them. Operator-owned
		// (runtime_wsl_exe, runtime_wsl_user), never gateway-supplied; empty
		// everywhere but a configured Windows host.
		WSL: localPolicy.WSL,
		// Memory held back from the WSL2 VM's RAM pool that wsl processes are
		// admitted against. Operator-owned (OP_AGENT_WSL_RAM_RESERVE_MB,
		// default 1024), never gateway-supplied.
		WSLRAMReserveMB: cfg.WSLRAMReserveMB,
		// A process_tree "job" generation's tree (#424, Windows) is
		// registered with the measurers' registry, so its RAM and per-GPU
		// VRAM are charged to the root pid the manager asks about.
		ProcessTrees: collector.RegisterProcessTree,
	})
	defer mgr.Close()
	logBufferPerSpec, logBufferTotal := mgr.Logs().Capacity()
	// Per-process VRAM measurement is a HARDWARE capability, not a negotiated
	// feature (design spec §5): NewVRAMMeasurer has a nil Measure on hosts
	// that cannot measure (Apple unified memory, no GPU at all, neither
	// nvidia-smi nor an AMD source), and SetMeasurer(nil) is exactly
	// NewManager's own default -- operator VRAM estimates stand.
	//
	// The measurer is chosen per PLATFORM, inside the collector package: every
	// non-Windows host gets the nvidia-smi compute-apps measurer when nvidia-smi
	// exists, Linux hosts additionally an AMD one (DRM fdinfo, else KFD sysfs)
	// side by side with it, while Windows gets the PDH one or none, never
	// compute-apps -- which under WDDM reports `[N/A]` per process, parses to
	// 0, and would override every operator estimate with a measured zero. Do
	// not call a specific measurer's constructor from here; that routes around
	// the split. Every answer carries its GPU's vendor, so a mixed host's
	// NVIDIA 0 and AMD 0 never collide.
	vramMeasurer := collector.NewVRAMMeasurer()
	mgr.SetMeasurer(runtimeMeasurer(vramMeasurer))
	deps.VRAMMeasurable = vramMeasurer.Measurable
	// The hardware report names the runtime's legacy vendor (the same
	// detection as GPUVendor above) so the gateway stores and backfills
	// exactly the vendor this agent gives a GPU without one, never one
	// guessed from a report a timed-out GPU collector left incomplete.
	deps.GPULegacyVendor = string(runtimeGPUVendor(gpus))
	// Per-process host-RAM measurement is the same kind of hardware capability
	// and is wired the same way: NewRAMMeasurer picks RSS off Windows and the
	// private working set on it, and returns nil on a host that cannot read
	// process memory, where SetRAMMeasurer(nil) is NewManager's own default.
	// Measured RAM is both reported (Status/telemetry, and the gateway's
	// spec write-back) and read by admission: the host-RAM pool charges every
	// running process max(live measurement, the spec's pushed demand), and the
	// cold-start RAM bootstrap path applies only while a spec's RAM demand is
	// still unknown: its declared demand is 0 AND no measurement has landed yet.
	// With no measurer installed, operator RAM demands stand unmeasured.
	mgr.SetRAMMeasurer(collector.NewRAMMeasurer())
	// A wsl instance's VRAM is the WSL VM's: Windows charges all of the VM's GPU
	// memory to its worker process (vmwp), which the VRAM measurer above reads
	// once it is told the worker's pid. NewWSLVMWorkerPIDs finds every VM
	// worker on Windows and is nil elsewhere, where SetWSLVMPIDs(nil) is
	// NewManager's own default: no VM figure, and a wsl spec's VRAM stays its
	// operator estimate.
	mgr.SetWSLVMPIDs(collector.NewWSLVMWorkerPIDs())

	agentKey, err := agentkey.Parse(cfg.AgentKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "server-agent: %v\n", err)
		os.Exit(2) //nolint:gocritic // exitAfterDefer: startup failure; process is exiting
	}
	deps.Interfaces = collector.NewInterfaceCollector(agentKey.Subkey(agentkey.PurposeInterfaceID))
	var src runtimectl.Source
	if cfg.RuntimeSource == config.RuntimeSourceFile {
		src = runtimectl.NewFileSource(cfg.RuntimeConfigPath)
	} else {
		src = runtimectl.NewGatewaySourceWithCacheKey(cfg.GatewayURL, cfg.Token, trustStore.HTTPClient(30*time.Second), cfg.RuntimeCachePath, agentKey.Subkey(agentkey.PurposeRuntimeCache))
	}
	var reporter runtimectl.RuntimeReporter // nil when the poster cannot report (never asserted unchecked)
	if r, ok := deps.Poster.(runtimectl.RuntimeReporter); ok {
		reporter = r // typed-nil discipline: assign only inside the ok branch
	}
	// Fix round 1, I2: the router's bind HOST is operator-controlled, never
	// gateway-supplied (only its PORT, router_listen, comes from the
	// gateway document) -- an explicit OP_AGENT_RUNTIME_ROUTER_BIND wins;
	// otherwise mirror internal/proxy's own mesh-identity derivation
	// (proxy.DeriveBindHost, the narrowest available default, matching the
	// in-module precedent); an empty result falls back to all interfaces,
	// which StartRouter itself announces at Warn when it actually binds.
	runtimeBindHost := cfg.RuntimeRouterBindHost
	if runtimeBindHost == "" {
		runtimeBindHost = proxy.DeriveBindHost(cfg.CertDir)
	}
	drv := runtimectl.NewDriver(mgr, src, featuresClient, reporter, runtimeBindHost)
	defer drv.Close()
	deps.RuntimeDriver = drv
	// The collect loop already reads each GPU's total memory and the host's
	// available RAM every cycle; this hands them to the manager so admission
	// (which runs on the manager's own goroutine and must not poll hardware)
	// decides on the latest sample. mgr is never nil here, so this is a real
	// non-nil interface value (see agent.Deps.HostInfo).
	deps.HostInfo = mgr
	// The capability probe sends the sdcpp source only if the gateway declares it.
	deps.GatewayFeatures = featuresClient
	// Relay-mode RPC members: the relay reports the head's holds to the
	// manager and holds a member's readiness until its relay listens.
	deps.RPCMembers = mgr
	// The one wire that closes the cert_mode=proxy gap: the gateway publishes
	// every proxy route with a hard-wired "http://127.0.0.1:<app.Port>"
	// upstream, but under cert_mode=proxy the router above binds the agent's
	// MESH identity (runtimeBindHost, derived from the leaf's SAN), so nothing
	// ever listened on that loopback address and every proxied request was a
	// 502 that could not self-heal. With this, a route whose upstream is a
	// loopback target on the router's CURRENT listen port is handed to the
	// router's http.Handler in process instead of being dialled. Only that one
	// port resolves (drv.LocalRouter), and only loopback upstreams are ever
	// offered to it (proxy.loopbackUpstreamPort); everything else still dials.
	if proxyManager != nil {
		proxyManager.SetLocalUpstream(drv.LocalRouter)
	}

	// Storage-server, copy-target and mirror roles: the transfer driver exists
	// only when a consumer does (the storage server, the installer, the mirror
	// service, the mirror client, or any of them together). Its
	// gate is Agent.TransferGate, but the Agent is built after Deps, so the
	// gate reads a late-bound pointer and stays closed until it is set.
	var agentRef atomic.Pointer[agent.Agent]
	var consumers []transfer.Consumer
	// When both roles run on one host they share one space tracker, so
	// neither overcommits a volume the other writes to.
	var sharedSpace *diskspace.Reservations
	if cfg.StorageConfigured() && cfg.InstallConfigured() {
		sharedSpace = diskspace.NewReservations(diskspace.Free, diskspace.VolumeOf)
	}
	var storageSrv *storage.Server
	// mirrorSvc serves the mirror on the storage listener (mirror_dir, which
	// Validate allows only with a storage dir); nil without it, or when the
	// mirror or the storage server failed to start.
	var mirrorSvc *serve.Service
	if cfg.StorageConfigured() {
		var mirrorHandler http.Handler
		if cfg.MirrorConfigured() {
			svc, err := newMirrorService(cfg, trustStore)
			if err != nil {
				// Degrade: the storage server keeps its other routes.
				slog.Error("storage mirror failed to start; continuing without serving the mirror", "error", err)
			} else {
				mirrorSvc, mirrorHandler = svc, svc.Handler()
			}
		}
		leaf := proxy.NewLeafHolder(cfg.CertDir)
		var getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)
		var leafLoaded func() bool
		var reloadLeaf func() error
		if cfg.CertDir != "" {
			if err := leaf.Reload(); err != nil {
				slog.Debug("storage: no gateway-issued leaf yet")
			}
			getCert, leafLoaded, reloadLeaf = leaf.GetCertificate, leaf.Loaded, leaf.Reload
		}
		// The listener's bind host follows the runtime router's rule
		// (agent-runtime-manager §4.6): an explicit storage_listen wins, else
		// the leaf's own mesh identity, else all interfaces (Start warns).
		storageHost := cfg.StorageListen
		if storageHost == "" && cfg.CertDir != "" {
			storageHost = proxy.DeriveBindHost(cfg.CertDir)
		}
		srv, err := storage.New(storage.Options{
			BinariesDir:     cfg.StorageBinariesDir,
			ModelsDir:       cfg.StorageModelsDir,
			ListenHost:      storageHost,
			ListenPort:      cfg.StorageListenPort,
			HFTokenEnv:      cfg.StorageHFTokenEnv,
			HFEndpoint:      cfg.StorageHFEndpoint,
			MaxConcurrent:   cfg.StorageMaxConcurrentTransfers,
			MaxTransferMbps: cfg.StorageMaxTransferMbps,
			GetCertificate:  getCert,
			LeafLoaded:      leafLoaded,
			ReloadLeaf:      reloadLeaf,
			Reservations:    sharedSpace,
			Mirror:          mirrorHandler,
		})
		if err != nil {
			// Degrade: the agent keeps its other roles.
			slog.Error("storage server failed to start; continuing without the storage role", "error", err)
			if mirrorSvc != nil {
				_ = mirrorSvc.Close()
				mirrorSvc = nil
			}
		} else {
			if mirrorSvc != nil {
				// Deferred before the storage server's Close, so it runs
				// after it: the listener stops serving the handler before
				// Close closes the store behind it.
				defer mirrorSvc.Close()
				consumers = append(consumers, mirrorSvc)
			}
			storageSrv = srv
			defer storageSrv.Close()
			consumers = append(consumers, storageSrv)
			deps.Storage = storageSrv
			deps.CertReloaders = append(deps.CertReloaders, storageSrv.ReloadCert)
		}
	}
	if ledger != nil {
		prewarmCtx, stopPrewarm := context.WithCancel(context.Background())
		defer stopPrewarm()
		// One goroutine prewarms the binary hash cache and re-verifies the
		// snapshot packages (their verification state and recomputed
		// digest in the installed inventory), woken by a latest-wins
		// trigger (start, every 10 minutes) and by the ledger changing (an
		// install committed, a package deleted, a verification state
		// changed: the pass after that one finds nothing new).
		prewarm := make(chan struct{}, 1)
		ledgerChanged := ledger.Subscribe()
		trigger := func() {
			select {
			case prewarm <- struct{}{}:
			default:
			}
		}
		if cfg.InstallAllowScripts && !install.NativeScriptsSupported() {
			slog.Warn("install_allow_scripts is on, but install scripts never run as root or natively on Windows; scripted packages are refused")
		}
		inst, err := install.New(install.Options{
			BinariesDir:            cfg.InstallBinariesDir,
			ModelsDir:              cfg.InstallModelsDir,
			MaxConcurrent:          cfg.StorageMaxConcurrentTransfers,
			TLSConfig:              trustStore.ClientTLSConfig,
			Free:                   diskspace.Free,
			VolumeOf:               diskspace.VolumeOf,
			Reservations:           sharedSpace,
			AllowInstalledBinaries: cfg.RuntimeAllowInstalledBinaries,
			// Install scripts run only under the operator's opt-in and never
			// natively on Windows. As uid 0 the installer refuses each
			// scripted package with install.script_root_refused (Options.IsRoot);
			// Caps reports the effective value and this host's package
			// platform.
			AllowScripts:  cfg.InstallAllowScripts && goruntime.GOOS != "windows",
			ScriptTimeout: cfg.InstallScriptTimeout,
			Platform:      install.NativePlatform(),
			// The installer records every install two-phase (Begin before
			// the rename, Commit after it), deletes through the ledger and
			// reports its committed records as the installed inventory.
			Ledger: ledger,
			// A delete refuses while an instance runs a package binary.
			BinariesInUse: mgr.BinariesInUse,
			// Each install_wsl_roots entry is a copy target in its distro,
			// reached through the install helper there (Windows only in
			// practice: runtime_wsl_exe has no default elsewhere).
			WSLTargets: wslTargets,
			// The mirror environment of the next install script, per target
			// (nil: no mirror).
			MirrorEnv: mirrorEnvHook(mirrorClient),
			// Scripts in a distro run as runtime_wsl_user there (never as
			// root: install_wsl_roots requires a non-root user), so the
			// opt-in alone decides for the WSL targets.
			WSLAllowScripts: cfg.InstallAllowScripts,
		})
		if err != nil {
			// Degrade: the agent keeps its other roles and offers no copies
			// (no install block in the sample).
			slog.Warn("installer failed to start; continuing without the copy-target role", "error", err)
		} else {
			defer inst.Close()
			consumers = append(consumers, inst)
			deps.Install = inst
			if len(cfg.InstallWSLRoots) > 0 {
				// The WSL targets' helper checks run here, never on the
				// telemetry loop (a check is up to three wsl.exe calls),
				// at start and every WSLStatusInterval. A check never starts
				// a stopped distro; the install block reports what the last
				// one found.
				go func() {
					t := time.NewTicker(install.WSLStatusInterval)
					defer t.Stop()
					for {
						inst.RefreshWSLTargets(prewarmCtx)
						select {
						case <-prewarmCtx.Done():
							return
						case <-t.C:
						}
					}
				}()
			}
			go func() {
				t := time.NewTicker(10 * time.Minute)
				defer t.Stop()
				for {
					select {
					case <-prewarmCtx.Done():
						return
					case <-prewarm:
						ledger.Prewarm(prewarmCtx)
						ledger.Reverify(prewarmCtx)
					case <-ledgerChanged:
						ledger.Prewarm(prewarmCtx)
						ledger.Reverify(prewarmCtx)
					case <-t.C:
						trigger()
					}
				}
			}()
			trigger()
		}
	}
	if mirrorClient != nil {
		consumers = append(consumers, mirrorClient)
	}
	// The mirror hook reports what runs: a struct value, so never a typed-nil
	// interface, and only set when a mirror role runs at all.
	if mirrorSvc != nil || mirrorClient != nil {
		deps.Mirror = mirrorCaps{serve: mirrorSvc, storage: storageSrv, client: mirrorClient}
	}
	// The transfer driver exists whenever a consumer does -- a storage server,
	// an installer, a mirror service or a mirror client -- so a mirror-client-
	// only agent also polls and receives the document that carries its mirror
	// section.
	if len(consumers) > 0 {
		transferSrc := transfer.NewGatewaySource(cfg.GatewayURL, cfg.Token, trustStore.HTTPClient(30*time.Second), cfg.TransferCachePath(), agentKey.Subkey(agentkey.PurposeTransferCache))
		gate := func(ctx context.Context) bool {
			ag := agentRef.Load()
			return ag != nil && ag.TransferGate()(ctx)
		}
		deps.Transfers = transfer.NewDriver(transferSrc, gate, consumers...)
	}

	a := agent.NewFromDeps(cfg, deps)
	agentRef.Store(a)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if storageSrv != nil {
		// A bind failure degrades to "not listening" (reported in the storage
		// capabilities); the agent keeps its other roles.
		if err := storageSrv.Start(ctx); err != nil {
			slog.Error("storage listener failed to start", "error", err)
		}
	}
	if mirrorClient != nil {
		// The forwarder's listeners and the WSL config pass run until ctx
		// ends; nothing listens before the first document.
		mirrorClient.Start(ctx)
	} else {
		// mirror_client off: an earlier client's files (marker first) would
		// keep pip and uv pointing at a forwarder that no longer listens.
		startMirrorClientCleanup(ctx, goruntime.GOOS, wslTargets)
	}

	slog.Info("server-agent starting",
		"version", agent.Version,
		"gateway", gatewayHost(cfg.GatewayURL),
		"interval", cfg.Interval.String(),
		"gpu_collectors", collectorNames(gpus),
		"scrape", scraper != nil,
		"model_status", loaded != nil,
		"power_sources", collector.PowerSources(power),
		"temp_sources", collector.TempSources(temp),
		"verbose", cfg.Verbose,
		"transport", cfg.Transport,
		"cert_mode", cfg.CertMode,
		"runtime_source", cfg.RuntimeSource,
		"mirror_serve", mirrorSvc != nil,
		"mirror_client", mirrorClient != nil,
		"agent_key_configured", cfg.AgentKey != "")
	// runtime_manager activation is no longer known synchronously at this
	// point (fix round 1, I3: no more one-shot startup probe) -- the
	// Driver's own Sync logs the transition itself the first time it
	// resolves negotiation (see runtime.Driver.Sync/stopAll), which is the
	// honest place for this fact to be observed.
	// Detailed resolved config for debugging. The token is NEVER logged, even
	// here. cert_reload_command IS included at Debug (unlike the Info line
	// above) — Debug is opt-in via -v/--verbose for local troubleshooting, and
	// an operator diagnosing a certificate reload needs to see what command
	// actually ran; it is still never surfaced by default.
	slog.Debug("resolved config", append(resolvedConfigAttrs(cfg),
		"runtime_router_bind_host", runtimeBindHost,
		// The RESOLVED capacities, not the configured ones: NewLogStore
		// clamps a too-small or absent value, and an operator who set one
		// needs to see what it actually became rather than what they typed.
		"runtime_log_buffer_bytes", logBufferPerSpec,
		"runtime_log_buffer_total_bytes", logBufferTotal)...)
	// A loopback runtime_router_bind under cert_mode=proxy is the workaround
	// operators used to repair the proxied path before the in-process wiring
	// above existed. It is no longer needed, and it is no longer free: it
	// confines the router to loopback, so an application that is NOT
	// proxy-switched -- routed as plain http to this same port -- becomes
	// unreachable from the gateway with no other symptom. Said here, at
	// startup, rather than only in a release note, because the hosts that
	// carry the workaround are exactly the ones nobody will re-read the notes
	// for.
	if cfg.CertMode == config.CertModeProxy && isLoopbackHost(runtimeBindHost) {
		slog.Warn("runtime_router_bind is a loopback address under cert_mode=proxy; the proxied path no longer needs it (the agent serves its own router in process) and it makes a plain-http route to this server unreachable -- consider clearing it",
			"runtime_router_bind", runtimeBindHost)
	}

	if err := a.Run(ctx); err != nil {
		slog.Error("server-agent run failed", "err", err)
		os.Exit(1) //nolint:gocritic // process is exiting; defer cleanup is moot
	}
	slog.Info("server-agent shutdown complete")
}

// runSubcommand runs the modes that return before config.Load (they need no
// gateway, token or config file) and reports whether args named one.
func runSubcommand(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case "-license":
		fmt.Fprint(stdout, licenseNotice())
		return 0, true
	case "hostpower":
		// hostpower runs on a Proxmox host as its own systemd service.
		return hostpower.Main(args[1:], stdout, stderr), true
	case "helper":
		// helper is the root-only RAPL/DMI reader serving the unprivileged
		// agent over a Unix socket.
		return helper.Main(args[1:], stdout, stderr), true
	case "install-helper":
		// install-helper is this binary's Linux build run inside a WSL
		// distro by the Windows agent (wsl.exe -d <distro> -u
		// <runtime_wsl_user> --cd / --exec <helper> install-helper <cmd>):
		// it holds no state.
		return installhelper.Main(args[1:], stdin, stdout, stderr), true
	case "mirror-setup":
		// mirror-setup is the root-only, Linux-only system setup of the
		// mirror client (/etc/pip.conf, /etc/uv/uv.toml); it never contacts
		// the network.
		return mirrorsetup.Main(args[1:], stdout, stderr), true
	}
	return 0, false
}

// isLoopbackHost reports whether host is the exact name "localhost" or an IP
// literal on the loopback interface. Used ONLY for the startup advisory above
// -- it decides what to say, never what to route. The routing-side predicate
// is proxy.loopbackUpstreamPort, which is deliberately stricter because a
// mistake there diverts traffic rather than printing a needless line.
func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// proxyRoutes converts the config's local TLS-proxy routes into the proxy
// package's Route type. Both are just listen+upstream; the config values are
// already validated (config.Validate), so this is a pure shape adapter.
func proxyRoutes(in []config.ProxyRoute) []proxy.Route {
	if len(in) == 0 {
		return nil
	}
	out := make([]proxy.Route, 0, len(in))
	for _, r := range in {
		out = append(out, proxy.Route{Listen: r.Listen, Upstream: r.Upstream})
	}
	return out
}

func shouldRefreshGatewayTrust(cfg config.Config) bool {
	u, err := url.Parse(cfg.GatewayURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	return cfg.CAFile != "" || cfg.CACacheFile != "" || cfg.CAPEM != "" || cfg.CertDir != ""
}

// newLogger builds the process logger: a text handler to stderr at Debug when
// verbose, else Info.
func newLogger(verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

// gatewayHost returns just the host of the gateway URL for logging (never the
// token — the URL carries no secret, but we log the bare host to stay concise).
func gatewayHost(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// collectorNames lists the detected GPU collector names for the startup log.
func collectorNames(gpus []collector.GPUCollector) []string {
	names := make([]string, 0, len(gpus))
	for _, g := range gpus {
		names = append(names, g.Name())
	}
	return names
}

// ledgerDirs are the install directories the ledger validates its records
// against: the native install dirs and every install_wsl_roots entry by
// distro (a WSL record must lie in its distro's root).
func ledgerDirs(cfg config.Config) install.LedgerDirs {
	dirs := install.LedgerDirs{Binaries: cfg.InstallBinariesDir, Models: cfg.InstallModelsDir}
	for _, r := range cfg.InstallWSLTargets() {
		if dirs.WSLRoots == nil {
			dirs.WSLRoots = map[string]string{}
		}
		dirs.WSLRoots[r.Distro] = r.Root
	}
	return dirs
}

// wslInstallTargets builds the helper client of every configured WSL install
// root (config.InstallWSLTargets; Validate paired each root with its distro's
// helper and requires runtime_wsl_exe and a non-root runtime_wsl_user). The
// calls carry the agent's base environment and nothing into the distro
// (runtimectl.WSLHelperEnv) and stream through runtimectl.ExecWSLStreamRunner.
// nil when none is configured.
func wslInstallTargets(cfg config.Config) map[string]*install.WSLTarget {
	roots := cfg.InstallWSLTargets()
	if len(roots) == 0 {
		return nil
	}
	targets := make(map[string]*install.WSLTarget, len(roots))
	env := runtimectl.WSLHelperEnv(os.Getenv)
	for _, r := range roots {
		targets[r.Distro] = &install.WSLTarget{
			Distro: r.Distro, Root: r.Root, Helper: r.Helper,
			Exe: cfg.RuntimeWSLExe, User: cfg.RuntimeWSLUser,
			Env: env, Run: runtimectl.ExecWSLStreamRunner,
		}
	}
	return targets
}

// installedBinaryVerifier is the local policy's InstalledBinaries: the ledger
// when the operator turned runtime_allow_installed_binaries on AND an install
// binaries dir is configured AND the ledger opened; an untyped nil otherwise
// (never a typed-nil interface, which Permit would take for a verifier and
// call). Nothing the gateway sends reaches this decision (ADR-024).
func installedBinaryVerifier(cfg config.Config, ledger *install.Ledger) runtimectl.InstalledBinaryVerifier {
	if !cfg.RuntimeAllowInstalledBinaries || cfg.InstallBinariesDir == "" || ledger == nil {
		return nil
	}
	return ledger
}

// runtimeGPUVendors lists every distinct recognised vendor among the detected
// collectors, in detection order. The runtime uses it as the host's vendor
// set only until the first host info names a GPU; from then on the vendors of
// the reported GPUs stand (runtime topology), so an installed but GPU-less
// tool never makes the host look mixed.
func runtimeGPUVendors(gpus []collector.GPUCollector) runtimectl.GPUVendors {
	var out runtimectl.GPUVendors
	for _, g := range gpus {
		v := runtimectl.ParseGPUVendor(g.Name())
		if v != runtimectl.GPUVendorNone && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// runtimeGPUVendor picks the runtime manager's GPU vendor from the detected
// collectors: the FIRST one this package's runtime seam recognises, which
// preserves DetectGPUCollectors' own nvidia -> amd -> apple precedence on a
// host that somehow presents more than one. No recognised collector (a
// CPU-only host, or a vendor the collectors know but the runtime seam does
// not) yields GPUVendorNone.
//
// The name -> vendor mapping itself lives in internal/runtime
// (ParseGPUVendor), not here, so it is covered by that package's tests
// instead of by a func in package main that nothing exercises.
func runtimeGPUVendor(gpus []collector.GPUCollector) runtimectl.GPUVendor {
	for _, g := range gpus {
		if v := runtimectl.ParseGPUVendor(g.Name()); v != runtimectl.GPUVendorNone {
			return v
		}
	}
	return runtimectl.GPUVendorNone
}

// runtimeMeasurer adapts the collector's VRAM measurer, which answers
// pid -> collector.GPUKey -> MiB, to the runtime manager's pid ->
// runtimectl.GPUKey -> MB. The vendor strings are the same wire values on both
// sides (ParseGPUVendor). A nil Measure stays nil, which is SetMeasurer's "no
// measurement".
func runtimeMeasurer(m collector.VRAMMeasurer) func(pids []int) map[int]map[runtimectl.GPUKey]int {
	if m.Measure == nil {
		return nil
	}
	return func(pids []int) map[int]map[runtimectl.GPUKey]int {
		byPID := m.Measure(pids)
		if byPID == nil {
			return nil
		}
		out := make(map[int]map[runtimectl.GPUKey]int, len(byPID))
		for pid, byGPU := range byPID {
			if byGPU == nil {
				out[pid] = nil
				continue
			}
			keyed := make(map[runtimectl.GPUKey]int, len(byGPU))
			for k, mb := range byGPU {
				keyed[runtimectl.GPUKey{Vendor: runtimectl.ParseGPUVendor(k.Vendor), Index: k.Index}] = mb
			}
			out[pid] = keyed
		}
		return out
	}
}

// powerConfig maps the resolved config onto the power collectors' settings.
func powerConfig(cfg config.Config) collector.PowerConfig {
	return collector.PowerConfig{
		LHMURL:                  cfg.LHMURL,
		PowercapRoot:            cfg.PowercapRoot,
		HostpowerURL:            cfg.HostpowerURL,
		HostpowerToken:          cfg.HostpowerToken,
		HostpowerTLSFingerprint: cfg.HostpowerTLSFingerprint,
		HelperSocket:            cfg.HelperSocket,
	}
}

// loggedHostpowerFingerprint is the hostpower_tls_fingerprint value of the
// resolved-config line: a valid fingerprint as is (Load has normalised it),
// empty as empty, and anything else as "(invalid)", since an invalid value may
// be a token pasted into the wrong field.
func loggedHostpowerFingerprint(fp string) string {
	if fp == "" || config.ValidHostpowerFingerprint(fp) {
		return fp
	}
	return "(invalid)"
}

// resolvedConfigAttrs returns the config-derived attributes of the Debug
// "resolved config" line. The hostpower token is a secret and is reported only
// as hostpower_token_set; the value never reaches a log attribute. An invalid
// hostpower_tls_fingerprint is logged as "(invalid)".
func resolvedConfigAttrs(cfg config.Config) []any {
	return []any{
		"gateway_url", cfg.GatewayURL,
		"metrics_url", cfg.MetricsURL,
		"model_status_url", cfg.ModelStatusURL,
		"model_status_format", cfg.ModelStatusFormat,
		"lhm_url", cfg.LHMURL,
		"powercap_root", cfg.PowercapRoot,
		"hostpower_url", cfg.HostpowerURL,
		"hostpower_token_set", cfg.HostpowerToken != "",
		"hostpower_tls_fingerprint", loggedHostpowerFingerprint(cfg.HostpowerTLSFingerprint),
		"helper_socket", cfg.HelperSocket,
		"cert_mode", cfg.CertMode,
		"cert_dir", cfg.CertDir,
		"cert_reload_command", cfg.CertReloadCommand,
		"cert_poll_interval", cfg.CertPollInterval.String(),
		"ca_file", cfg.CAFile,
		"ca_cache_file", cfg.CACacheFile,
		"ca_pem_set", cfg.CAPEM != "",
		"tls_insecure", cfg.TLSInsecure,
		"interval", cfg.Interval.String(),
		"system_report_interval", cfg.SystemReportInterval.String(),
		"runtime_config_path", cfg.RuntimeConfigPath,
		"runtime_cache_path", cfg.RuntimeCachePath,
		"config_files_dir", cfg.ConfigFilesDir,
		"runtime_allowed_binaries", len(cfg.RuntimeAllowedBinaries),
		"runtime_allowed_dirs", len(cfg.RuntimeAllowedDirs),
		"runtime_allowed_log_dirs", len(cfg.RuntimeAllowedLogDirs),
		"runtime_allow_binary_dirs", cfg.RuntimeAllowBinaryDirs,
		"runtime_allow_installed_binaries", cfg.RuntimeAllowInstalledBinaries,
		"storage_binaries_dir", cfg.StorageBinariesDir,
		"storage_models_dir", cfg.StorageModelsDir,
		"install_binaries_dir", cfg.InstallBinariesDir,
		"install_models_dir", cfg.InstallModelsDir,
		"vram_headroom_mb", cfg.VRAMHeadroomMB,
		"host_ram_reserve_mb", cfg.HostRAMReserveMB,
		"wsl_ram_reserve_mb", cfg.WSLRAMReserveMB,
		"ram_bootstrap_guess_mb", cfg.RAMBootstrapGuessMB,
		"eviction_grace_seconds", cfg.EvictionGraceSeconds,
	}
}

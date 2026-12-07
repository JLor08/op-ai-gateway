// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/gateway"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// App-health loop tunables are package vars, not consts, so tests can shrink
// them (notably appHealthRetryGap -> ~1ms) to stay fast.
var (
	// appHealthDefaultInterval is the fail-open probe cadence used when the
	// health_check_interval_seconds setting cannot be read.
	appHealthDefaultInterval = 30 * time.Second
	// appHealthRetryGap is the wait between a failed probe and its single retry.
	appHealthRetryGap = 2 * time.Second
	// appHealthProbeConcurrency bounds concurrent probes within one server.
	appHealthProbeConcurrency = 8
	// audioCppVoicesBackoff is how long a mapping whose voices listing failed is
	// left alone before the audio.cpp pass asks again (see voicesBackoff). A
	// server that does not serve the listing then costs one small GET per loaded
	// tts mapping per backoff window instead of one per health tick. The agent
	// pass's speech params /v1/models pull (speechParamsBackoff) shares this window
	// length, so the one tunable paces both failing reads.
	audioCppVoicesBackoff = 5 * time.Minute
	// speechRateRetryBackoff is how long a mapping whose speech rate benchmark the
	// loop started is left alone before the pass starts it again while the mapping
	// still has no usable rate (see ensureSpeechRate): a benchmark that failed, or a
	// model that cannot synthesize, then costs one run per window instead of one per
	// health tick. A rate that appears ends the wait on the next tick, and a model
	// whose identity changed is not held by it.
	speechRateRetryBackoff = 5 * time.Minute
	// decisionProbeRetryBackoff is how long a mapping whose decision probe (either verdict)
	// stated no verdict (a timeout, a 503 while the model loads, an answer
	// without the probe's answer) is left alone before the pass asks again (see
	// settleSystemOne), so an upstream that cannot answer costs one tiny POST per
	// window instead of one per health tick. It is also the first window of a
	// probe the upstream refused (a 400, 405 or 422), which doubles from there.
	decisionProbeRetryBackoff = 5 * time.Minute
	// decisionProbeRefusedBackoffCap bounds the window a refused decision probe (either verdict)
	// doubles towards: a model that keeps refusing the probe is asked once an
	// hour at most, so the probe does not keep it loaded.
	decisionProbeRefusedBackoffCap = time.Hour
)

// systemOneProbeTimeout bounds one System One decision probe (probeSystemOne).
// It is the probe's own, not the loop's probeTimeout: the answer is a real
// inference, which a slow model would never finish within the few seconds a
// reachability probe gets, so the verdict would never settle and the retry
// every decisionProbeRetryBackoff would keep refreshing an agent child's idle timer.
const systemOneProbeTimeout = 30 * time.Second

// healthStore is the store surface the app-health loop needs. *store.SQLiteStore
// and *routing.MemoryStore both satisfy it.
type healthStore interface {
	AIServers(ctx context.Context) ([]routing.AIServer, error)
	AIServerByID(ctx context.Context, id string) (routing.AIServer, error)
	ApplicationsByServer(ctx context.Context, serverID string) ([]routing.Application, error)
	SetServerHealth(ctx context.Context, serverID, health string) error
	MappingsByApplication(ctx context.Context, applicationID string) ([]routing.ModelMapping, error)
	UpdateMappingContextProbe(ctx context.Context, id string, contextSize int, at time.Time) error
	// MappingCapabilities reads a mapping's stored capability rows -- the
	// baseline writeCapabilityRows judges a fresh probe result against, for
	// both the operator's precedence rule and change detection. An absent
	// capability is UNKNOWN and simply has no row.
	MappingCapabilities(ctx context.Context, mappingID string) ([]routing.CapabilityRow, error)
	// UpsertMappingCapabilities writes the capability rows this probe pass
	// determined -- every verdict it reads off the same /props document,
	// live-progress included, and the image verdict of a stable-diffusion.cpp
	// capability document. UNLIKE UpdateMappingContextProbe it carries no
	// metrics_locked guard; see its doc comment on the store interface
	// (routing.MappingStore) for the full argument, and note it applies no
	// precedence rule of its own -- this caller does, via
	// routing.WritableCapabilityRows.
	UpsertMappingCapabilities(ctx context.Context, mappingID string, rows []routing.CapabilityRow) error
	// MappingReasoning and UpsertMappingReasoning are the reasoning-levels
	// read and write (migration 125): the /props probe reads the row on file
	// to leave a manual one alone and to skip an unchanged one, then writes.
	// See routing.MappingStore for the contract of both.
	MappingReasoning(ctx context.Context, mappingID string) (routing.ReasoningSetting, bool, error)
	UpsertMappingReasoning(ctx context.Context, mappingID string, rs routing.ReasoningSetting) error
	// ModelMappingCache and UpsertModelMappingCache are the voices cache's read
	// and write (#251): writeVoicesCache reads the row on file to detect a
	// change and writes only when the normalized payload differs. See
	// routing.MappingStore for the contract of both.
	ModelMappingCache(ctx context.Context, mappingID, cacheType string) ([]routing.ModelMappingCacheRow, error)
	UpsertModelMappingCache(ctx context.Context, row routing.ModelMappingCacheRow) error
	InsertServerAvailabilitySample(ctx context.Context, sample routing.ServerAvailabilitySample) error
	// RuntimeSpecsByApplication lists the runtime specs joined to the app's
	// mappings (RuntimeSpec.MappingID keys back to the mapping). The {model}
	// pass uses it to build PER-MAPPING upstream credentials for a
	// server_agent application (routing.SpecUpstreamAuth -- the resolver and
	// benchmark-runner precedent) instead of the app-level token: each
	// mapping's child can carry its own api key (issue #58).
	RuntimeSpecsByApplication(ctx context.Context, appID string) ([]routing.RuntimeSpec, error)
}

// availabilityHeartbeat: the health loop writes an availability sample at least
// this often per server even when the state is unchanged (anchors "still up" and
// bounds observer-gap resolution). Package var so tests can shorten it.
var availabilityHeartbeat = 5 * time.Minute

// availWriteState is the last availability sample written for a server, used to
// dedup unchanged states between heartbeats: a new sample is written only when
// the (health, agentReporting) state changed or the heartbeat is due.
type availWriteState struct {
	health           string
	agentReporting   bool
	netbirdConnected bool
	at               time.Time
}

// maxProbedContextSize is the ceiling for a probed n_ctx; a larger value is
// treated as a misbehaving upstream and ignored (never persisted).
const maxProbedContextSize = 100_000_000 // reject absurd n_ctx from a misbehaving upstream

// netbirdOnlyOffMeshError is recorded as an off-mesh application's LastError when
// the netbird_only outbound restriction forces it unreachable, so the reason it
// dropped from routing / the offered-models set is visible in the health snapshot.
const netbirdOnlyOffMeshError = "netbird_only: off-mesh server excluded"

// healthSettings is the system-settings source the loop reads the probe
// interval from each cycle.
type healthSettings interface {
	SystemSettings(ctx context.Context) (map[string]string, error)
}

// modelSyncer reconciles an application's model mappings against its upstream —
// the same reconciliation as the manual "sync models" button — returning an
// error when the upstream model listing fails (in which case no mappings
// change). It backs the model_sync health-check mode: a successful reconcile
// means the application is reachable. It also supplies the loop's ONE way to
// reach a live *portal.Service: ActiveAgentPresenceTimeoutSeconds is the
// env-aware effective system-wide agent-presence-timeout default (honors both
// a saved System Settings value AND, absent one,
// OP_AI_GATEWAY_AGENT_PRESENCE_TIMEOUT_SECONDS — the same value the "Agent"
// status column uses), consulted by appHealthCycleConfig so the availability
// loop and that column never diverge. Satisfied by *portal.Service.
type modelSyncer interface {
	SyncApplicationModelsForApp(ctx context.Context, server routing.AIServer, app routing.Application) (portal.SyncResultDTO, error)
	ActiveAgentPresenceTimeoutSeconds(ctx context.Context) int
}

// agentRegistryBundle is the set of per-server ServerAgent registries the app-health
// loop touches: it reads presence recency, and at the end of a COMPLETE cycle it has
// to bound EVERY such registry to the live server set. It is deliberately ONE
// parameter — this call chain already carries a dozen positional arguments, and each
// future registry would otherwise add another.
//
// An interface (rather than a struct) is what keeps a plain `nil` a valid argument:
// the two use sites below are nil-guarded, so passing nil behaves exactly like the
// nil-safe registry pointers did before. *gateway.AgentPresenceRegistry satisfies it
// on its own, so a test that only cares about presence can still pass just that.
type agentRegistryBundle interface {
	ReportingWithin(serverID string, window time.Duration) bool
	Retain(live map[string]struct{})
	// HasFeature reports whether serverID's agent declared feature in its
	// last telemetry sample. false is the fail-closed default (nil registry,
	// never-reported server) -- the same contract as
	// agentFeaturesRegistry.Has, which backs it in production.
	HasFeature(serverID, feature string) bool
}

// agentRegistries is the production bundle: it delegates the presence read and fans
// the end-of-cycle Retain out to every registry. Both fields are nil-safe pointers,
// so a partially-wired bundle degrades instead of panicking.
type agentRegistries struct {
	presence    *gateway.AgentPresenceRegistry
	certReports *gateway.AgentCertReportRegistry
	transport   *gateway.AgentTransportRegistry
	// proxyStatus records what each ServerAgent reports as ACTUALLY running on
	// its local TLS-proxy routes (Certificates P4 Task 9); nil-safe. Its Retain
	// takes map[string]bool (not map[string]struct{} like its siblings — the
	// exact interface Task 10's switch reconcile consumes), so Retain below
	// converts the shared live set once per cycle.
	proxyStatus *gateway.AgentProxyStatusRegistry
	// runtimeStatus prunes the agent-runtime-manager per-server status/
	// file-mode registry (agent-runtime-manager Task 9, gateway.
	// NewRuntimeStatusRegistry). An inline interface, not a named concrete
	// type: gateway.runtimeStatusRegistry is unexported, so this field can
	// only ever be spelled structurally -- Go's interface satisfaction is
	// structural, so the exported constructor's *runtimeStatusRegistry return
	// value satisfies this without either side needing to name it. Left as
	// the interface's zero value (nil) in any test/wiring that does not care
	// about it; the explicit nil check in Retain below guards that (unlike
	// the other fields here, a nil INTERFACE cannot forward a method call to
	// a nil-safe receiver -- calling a method on a nil interface panics
	// regardless of the underlying method's own nil-receiver handling).
	runtimeStatus interface {
		Retain(live map[string]struct{})
	}
	// agentFeatures prunes the per-server declared-feature-set registry
	// (gateway.NewAgentFeaturesRegistry). Same inline-structural-interface
	// shape, and for exactly the same two reasons, as runtimeStatus above --
	// see its comment: the concrete type is unexported, and the explicit nil
	// check in Retain below is what makes the zero value safe.
	agentFeatures interface {
		Retain(live map[string]struct{})
		Has(serverID, feature string) bool
	}
}

func (a agentRegistries) ReportingWithin(serverID string, window time.Duration) bool {
	return a.presence.ReportingWithin(serverID, window)
}

func (a agentRegistries) HasFeature(serverID, feature string) bool {
	if a.agentFeatures == nil {
		return false // nil interface field: same fail-closed default as the registry itself
	}
	return a.agentFeatures.Has(serverID, feature)
}

func (a agentRegistries) Retain(live map[string]struct{}) {
	a.presence.Retain(live)
	a.certReports.Retain(live)
	a.transport.Retain(live)
	if a.runtimeStatus != nil {
		a.runtimeStatus.Retain(live)
	}
	if a.agentFeatures != nil {
		a.agentFeatures.Retain(live)
	}
	liveBool := make(map[string]bool, len(live))
	for id := range live {
		liveBool[id] = true
	}
	a.proxyStatus.Retain(liveBool)
}

// reportingWithin / retain are the nil-guarded accessors every use site goes through,
// so a nil bundle (the many tests that pass no registry at all) is a no-op / false
// rather than a nil-interface panic.
func reportingWithin(agents agentRegistryBundle, serverID string, window time.Duration) bool {
	if agents == nil {
		return false
	}
	return agents.ReportingWithin(serverID, window)
}

func retainAgents(agents agentRegistryBundle, live map[string]struct{}) {
	if agents == nil {
		return
	}
	agents.Retain(live)
}

// hasAgentFeature is the nil-guarded accessor mirroring reportingWithin: a
// nil bundle (tests that pass no registries) means no evidence, so false.
func hasAgentFeature(agents agentRegistryBundle, serverID, feature string) bool {
	if agents == nil {
		return false
	}
	return agents.HasFeature(serverID, feature)
}

// appHealthRunner holds the FIXED collaborators for one app-health loop
// instance -- the dependencies that never change across a cycle. Building one
// struct (instead of threading each collaborator as its own positional
// parameter through runOnce/runForServer/probeServer) is what collapses the
// ~14-20 parameter lists those used to carry down to the handful that
// genuinely vary per call: see cycleCfg (the once-per-cycle settings
// snapshot) and cycleState (the mutable, cross-server accumulators).
type appHealthRunner struct {
	store        healthStore
	prober       provider.Prober
	syncer       modelSyncer
	registry     *gateway.AppHealthRegistry
	loaded       *gateway.LoadedModelRegistry
	agents       agentRegistryBundle
	groups       *gateway.GroupRegistry
	settings     healthSettings
	probeTimeout time.Duration
	cipher       *capture.Cipher
	now          func() time.Time
	// imageOptionsRegistry caches the image options each external
	// stable_diffusion_cpp application's capability document states
	// (probeSdcppCapabilities writes it, the portal reads it through the
	// Server). Nil is valid and means nobody consumes them: the options probe
	// is then not made at all.
	imageOptionsRegistry *gateway.AppImageOptionsRegistry
	// voicesBackoff remembers which mappings' voices listing failed lately, so
	// a static audio.cpp server without the listing, or an agent-launched child
	// the router finds cold, is not asked every tick (fetchAndCacheVoices,
	// shared by cacheAudioCppVoices and probeAgentVoices). Its zero value is
	// ready; the runner is used by pointer, never copied.
	voicesBackoff mappingBackoff
	// speechRate starts the speech rate benchmark for one mapping (ensureSpeechRate):
	// in production a late-bound handle on the gateway Server's
	// TriggerSpeechRateBenchmark (the runner is built before the Server exists). Nil
	// is valid and means the step is off: a runner without a Server never starts a
	// benchmark, never reads the rate caches for it and never invalidates a rate it
	// could not re-derive.
	speechRate gateway.SpeechRateTrigger
	// audioBenchmark starts the one-time automatic audio benchmark for one mapping
	// (startAudioBenchmarks): in production a late-bound handle on the gateway Server's
	// TriggerAudioBenchmark, like speechRate. Nil is valid and means the step is off.
	audioBenchmark gateway.AudioBenchmarkTrigger
	// audioBenchmarkSettled remembers the mappings the automatic audio benchmark is settled
	// for in this process, per replicable value of their spec (audioBenchmarkSettledKey):
	// their run was started, or the gateway refused them for what they are
	// (gateway.AudioAutoRunSettled). startAudioBenchmarks reads their spec (one read of the
	// application's specs per cycle) but neither asks about them nor reads their capability
	// rows again until the gateway restarts or the spec is made replicable or not -- except
	// that a changed voices list this loop writes for one (writeVoicesCache) forgets it,
	// because a clone model's presets are the one fact of such a refusal that changes
	// without an operator's edit.
	// Its zero value is ready; the runner is used by pointer, never copied.
	audioBenchmarkSettled mappingSet
	// speechRateBackoff remembers which mappings had a speech rate benchmark started
	// lately, so one that produced no rate is retried after speechRateRetryBackoff
	// and not on every tick. Its zero value is ready; the runner is used by
	// pointer, never copied.
	speechRateBackoff mappingBackoff
	// speechParamsBackoff remembers which agent-launched mappings' /v1/models pull
	// failed lately (the separate passthrough read probeAgentVoices folds in, #282),
	// so an agent child the router finds cold is not asked once per loaded tts
	// mapping per health tick. Its own back-off and not voicesBackoff's because it
	// is its own read that can fail independently. Its zero value is ready; the
	// runner is used by pointer, never copied.
	speechParamsBackoff mappingBackoff
	// systemOneSettled remembers the System One decision probes that stated a
	// verdict in this process, keyed by systemOneProbeKey (the mapping and the
	// identity of what serves it), so probeSystemOne asks each identity once
	// while its verdict stays on file (systemOneDue) and a gateway restart asks
	// it once again. systemOneBackoff paces the probes that stated none, under
	// the same key, and systemOneRefusals holds how long the window of a
	// refused one has grown (settleSystemOne). systemOneInFlight holds the ids
	// of the applications whose detached pass is running (startSystemOnePasses),
	// and systemOnePasses counts those passes, so a caller can wait for them;
	// the loop never does. Their zero values are ready; the runner is used by
	// pointer, never copied.
	systemOneSettled  mappingSet
	systemOneBackoff  mappingBackoff
	systemOneRefusals escalatingBackoff
	systemOneInFlight mappingSet
	systemOnePasses   sync.WaitGroup
	// decisionsSettled, decisionsBackoff and decisionsRefusals are the same
	// three memories for the OpenAI Decisions probe (ADR-098), under
	// decisionsProbeKey: separate from System One's, so one probe settling or
	// backing off never stops the other. It rides the same detached pass
	// (systemOneInFlight, systemOnePasses). Zero values are ready.
	decisionsSettled  mappingSet
	decisionsBackoff  mappingBackoff
	decisionsRefusals escalatingBackoff
}

// mappingSet is a set of mapping ids, safe for concurrent use: the loop's per-server cycles
// and its probe goroutines share it. Its zero value is ready.
type mappingSet struct {
	mu  sync.Mutex
	ids map[string]struct{}
}

// has reports whether mappingID is in the set.
func (m *mappingSet) has(mappingID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.ids[mappingID]
	return ok
}

// add puts mappingID in the set.
func (m *mappingSet) add(mappingID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ids == nil {
		m.ids = map[string]struct{}{}
	}
	m.ids[mappingID] = struct{}{}
}

// remove takes mappingID out of the set, if it is in it.
func (m *mappingSet) remove(mappingID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.ids, mappingID)
}

// tryAdd puts id in the set and reports true, or reports false when it is in
// the set already: one atomic step, for a caller that claims id.
func (m *mappingSet) tryAdd(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.ids[id]; ok {
		return false
	}
	if m.ids == nil {
		m.ids = map[string]struct{}{}
	}
	m.ids[id] = struct{}{}
	return true
}

// escalatingBackoff remembers, per mapping, the last back-off window a step
// opened for one key of that mapping, so the next window for the same key
// doubles (settleSystemOne: a System One probe the upstream refused). A
// different key -- a new identity behind the mapping -- starts from the base
// window again, and reset ends the streak. It is keyed by mapping id, so it
// is bounded by the mappings that ever opened a window. Mutex-guarded, since
// the detached passes of several applications share it; its zero value is
// ready.
type escalatingBackoff struct {
	mu   sync.Mutex
	last map[string]escalatedWindow
}

// escalatedWindow is the last window escalatingBackoff opened for a mapping,
// and the key it opened it for.
type escalatedWindow struct {
	key    string
	window time.Duration
}

// next returns the window to open for key of mappingID: base the first time,
// then twice the last one for the same key, at most ceiling.
func (e *escalatingBackoff) next(mappingID, key string, base, ceiling time.Duration) time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.last == nil {
		e.last = map[string]escalatedWindow{}
	}
	window := base
	if prev, ok := e.last[mappingID]; ok && prev.key == key {
		window = min(2*prev.window, ceiling)
	}
	e.last[mappingID] = escalatedWindow{key: key, window: window}
	return window
}

// reset ends mappingID's streak, if it has one.
func (e *escalatingBackoff) reset(mappingID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.last, mappingID)
}

// lateSpeechRateTrigger is the app-health runner's handle on the gateway Server's
// TriggerSpeechRateBenchmark, which cannot be handed over when the runner is built: the
// Server does not exist until gateway.New returns, and the runner is built (and its loop
// started) with the dependencies the Server is built from. The runner holds trigger, which
// answers false -- nothing started, so the loop asks again next tick -- until set binds the
// Server's method. The binding is atomic because the loop's probe goroutines read it while
// buildGatewayServer binds it.
type lateSpeechRateTrigger struct {
	fn atomic.Pointer[gateway.SpeechRateTrigger]
}

// set binds the Server's trigger (ServerDeps.SetSpeechRateTrigger).
func (l *lateSpeechRateTrigger) set(fn gateway.SpeechRateTrigger) { l.fn.Store(&fn) }

// lateAudioBenchmarkTrigger is lateSpeechRateTrigger for the one-time automatic audio
// benchmark: the runner's handle on the gateway Server's TriggerAudioBenchmark, which answers
// gateway.AudioAutoRunDeferred (nothing started, ask again) until set binds it
// (ServerDeps.SetAudioBenchmarkTrigger).
type lateAudioBenchmarkTrigger struct {
	fn atomic.Pointer[gateway.AudioBenchmarkTrigger]
}

// set binds the Server's trigger.
func (l *lateAudioBenchmarkTrigger) set(fn gateway.AudioBenchmarkTrigger) { l.fn.Store(&fn) }

// trigger is the gateway.AudioBenchmarkTrigger the runner calls: the bound one, or a refusal.
func (l *lateAudioBenchmarkTrigger) trigger(ctx context.Context, server routing.AIServer, app routing.Application, mapping routing.ModelMapping) gateway.AudioAutoRunAnswer {
	fn := l.fn.Load()
	if fn == nil || *fn == nil {
		return gateway.AudioAutoRunDeferred
	}
	return (*fn)(ctx, server, app, mapping)
}

// trigger is the gateway.SpeechRateTrigger the runner calls: the bound one, or a refusal.
func (l *lateSpeechRateTrigger) trigger(ctx context.Context, server routing.AIServer, app routing.Application, mapping routing.ModelMapping, identity string) bool {
	fn := l.fn.Load()
	if fn == nil || *fn == nil {
		return false
	}
	return (*fn)(ctx, server, app, mapping, identity)
}

// cycleCfg is the once-per-cycle settings snapshot read via
// appHealthCycleConfig (plus the cycle's timestamp): every server in one
// fleet pass, or the one server in a scoped pass, sees the SAME snapshot.
type cycleCfg struct {
	systemSeconds        int
	netbirdOnly          bool
	agentPresenceDefault int
	tNow                 time.Time
}

// cycleState bundles the mutable, cross-server bits threaded through one
// probe cycle: lastProbed/lastAvail persist across cycles (owned by the
// runAppHealthLoop goroutine and shared between its fleet and scoped passes),
// while seen/liveApps are throwaway per runOnce/runForServer call -- reset at
// the start of each.
type cycleState struct {
	lastProbed map[string]time.Time
	lastAvail  map[string]availWriteState
	seen       map[string]bool
	liveApps   map[string]struct{}
}

// cycleConfig reads the once-per-cycle settings snapshot (see
// appHealthCycleConfig) and stamps it with the cycle's timestamp.
func (r *appHealthRunner) cycleConfig(ctx context.Context) cycleCfg {
	systemSeconds, netbirdOnly, agentPresenceDefault := appHealthCycleConfig(ctx, r.settings, r.syncer)
	return cycleCfg{
		systemSeconds:        systemSeconds,
		netbirdOnly:          netbirdOnly,
		agentPresenceDefault: agentPresenceDefault,
		tNow:                 r.now(),
	}
}

// runAppHealthLoop probes application reachability and derives per-server health
// on an interval read from health_check_interval_seconds each cycle (re-read
// like the prune loop re-reads retention). It returns when ctx is cancelled.
//
// runner bundles every dependency (store/prober/syncer/registry/loaded/agents/
// groups/settings/probeTimeout/cipher/now) instead of taking each as its own
// parameter -- the caller builds it exactly like the test files already do to
// exercise runOnce/runForServer directly (see app_health_test.go). now
// defaults to time.Now().UTC when the caller leaves it nil (the production
// path via startAppHealthLoop).
func runAppHealthLoop(ctx context.Context, runner *appHealthRunner, serverTrigger <-chan string) {
	if runner.now == nil {
		runner.now = func() time.Time { return time.Now().UTC() }
	}
	// Per-application last-probe times so each application is probed on its own
	// effective cadence (its custom HealthCheckIntervalSeconds, else the system
	// setting). Persists across cycles; runOnce updates it in place.
	// Per-server last availability sample written, so the sampling below can dedup
	// unchanged states between heartbeats. Persists across cycles like lastProbed.
	state := &cycleState{
		lastProbed: make(map[string]time.Time),
		lastAvail:  make(map[string]availWriteState),
	}
	// Probe once immediately so server health + application reachability are
	// accurate within a probe cycle of STARTUP rather than only after the first
	// interval tick. The registry is lenient (unknown -> reachable) until then.
	select {
	case <-ctx.Done():
		return
	default:
	}
	interval := runner.runOnce(ctx, state)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case sid := <-serverTrigger:
			runner.runForServer(ctx, sid, state)
		case <-ticker.C:
			if next := runner.runOnce(ctx, state); next != interval {
				interval = next
				ticker.Reset(interval)
			}
		}
	}
}

// startAppHealthLoop launches runAppHealthLoop in a goroutine and returns its
// cancel func. It is a package var so a test can substitute a fake prober + fake
// store + short interval and observe the goroutine start/stop, mirroring
// startCapturePruneLoop. serverTrigger (may be nil) is the per-server immediate
// reaction channel — see appHealthRunner.runForServer; a nil channel is safe (a
// `case <-nil` in the loop select never fires).
var startAppHealthLoop = func(runner *appHealthRunner, serverTrigger <-chan string) context.CancelFunc {
	return startCancellable(func(ctx context.Context) { runAppHealthLoop(ctx, runner, serverTrigger) })
}

// appHealthInterval reads the probe cadence from settings, failing open to
// appHealthDefaultInterval on a read error.
func appHealthInterval(ctx context.Context, settings healthSettings) time.Duration {
	values, err := settings.SystemSettings(ctx)
	if err != nil {
		return appHealthDefaultInterval
	}
	return time.Duration(portal.HealthCheckIntervalSeconds(values)) * time.Second
}

// appHealthCycleConfig reads the once-per-cycle system settings in a single pass:
// the probe cadence (seconds), the netbird_only outbound-restriction toggle, and
// the system-wide agent-presence-timeout default (seconds). The cadence and
// netbird_only fail OPEN on a settings read error — the default cadence and
// netbird_only=false — so a settings glitch can never blackhole the whole fleet
// by marking every off-mesh server unreachable; netbird_only takes at most one
// health interval to take effect (it is re-read each cycle). The agent-presence
// default is read via syncer.ActiveAgentPresenceTimeoutSeconds — the loop's ONE
// path to a live *portal.Service (modelSyncer is satisfied by *portal.Service at
// all production call sites) — so it is the SAME env-aware effective default the
// "Agent" status column uses (a saved System Settings value wins, else
// OP_AI_GATEWAY_AGENT_PRESENCE_TIMEOUT_SECONDS); nil syncer (a test double that
// does not wire one) falls back to the hardcoded portal.DefaultAgentPresenceTimeoutSeconds.
func appHealthCycleConfig(ctx context.Context, settings healthSettings, syncer modelSyncer) (systemSeconds int, netbirdOnly bool, agentPresenceDefault int) {
	agentPresenceDefault = portal.DefaultAgentPresenceTimeoutSeconds
	if syncer != nil {
		agentPresenceDefault = syncer.ActiveAgentPresenceTimeoutSeconds(ctx)
	}
	values, err := settings.SystemSettings(ctx)
	if err != nil {
		return int(appHealthDefaultInterval / time.Second), false, agentPresenceDefault
	}
	return portal.HealthCheckIntervalSeconds(values), portal.NetbirdOnly(values), agentPresenceDefault
}

// runOnce runs one probe cycle: for every server, probe each ACTIVE
// application whose per-application interval has elapsed — its custom
// HealthCheckIntervalSeconds, else the system-wide setting read this cycle —
// reusing the last observed reachability for applications not yet due; then
// derive and persist each server's health from the current reachability of all
// its active applications. It updates state.lastProbed in place and returns the
// next wake interval: the finest active application cadence, floored at the
// minimum allowed probe interval, so the caller can pace the ticker.
func (r *appHealthRunner) runOnce(ctx context.Context, state *cycleState) time.Duration {
	cfg := r.cycleConfig(ctx)
	state.seen = make(map[string]bool)
	// Start from the system cadence so an all-default (or empty) fleet keeps
	// waking at the system interval; narrow to the finest custom cadence below.
	nextSeconds := cfg.systemSeconds

	// Live id sets for the loaded-model registry's Retain (drops entries for
	// deleted apps/servers). enumComplete gates Retain so a transient
	// per-server list error does not spuriously evict live entries.
	state.liveApps = make(map[string]struct{})
	liveServers := make(map[string]struct{})
	enumComplete := true

	servers, err := r.store.AIServers(ctx)
	if err != nil {
		log.Printf("app health: list servers failed: %v", err)
		return clampWakeInterval(nextSeconds)
	}
	for _, server := range servers {
		liveServers[server.ID] = struct{}{}
		var ok bool
		nextSeconds, ok = r.probeServer(ctx, server, cfg, state, nextSeconds)
		if !ok {
			enumComplete = false
		}
	}
	// Drop last-probe times for applications that no longer exist.
	for id := range state.lastProbed {
		if !state.seen[id] {
			delete(state.lastProbed, id)
		}
	}
	// Evict loaded-model entries for deleted apps/servers so the registry does not
	// grow unbounded over a long-running process. Skipped on an incomplete
	// enumeration so a transient store error can't wrongly evict live entries.
	if enumComplete {
		r.loaded.Retain(state.liveApps, liveServers)
		// Same bound for the cached sd-server image options (nil-safe).
		r.imageOptionsRegistry.Retain(state.liveApps)
		// Bound the agent-presence + availability-dedup state to live servers so a
		// deleted server does not leave a stale entry behind (nil-safe on presence).
		retainAgents(r.agents, liveServers)
		for id := range state.lastAvail {
			if _, live := liveServers[id]; !live {
				delete(state.lastAvail, id)
			}
		}
		// Refresh the model-group registry snapshot as the periodic backstop (the
		// portal refreshes it synchronously after each group / model-setting write;
		// this catches any missed / out-of-band change). Best-effort: RefreshGroups
		// only swaps its snapshot on success, so a transient store error keeps the
		// last good view. Nil-safe.
		_ = r.groups.RefreshGroups(ctx)
	}
	return clampWakeInterval(nextSeconds)
}

// applyCapabilityWrite persists everything ONE probe response said about a
// mapping's upstream build as model_mapping_capabilities rows (#49-3) -- the
// common tail of both probe passes below (the {model}-template branch and the
// single-probe branch of probeServer), called once per mapping with the caps
// AND the live-progress verdict that probe already attributed to it (via
// provider.PickModelCapabilities / PickModelLiveProgressSupport on the
// {model} branch, or the matched ModelInfo's own fields on the single-probe
// branch).
//
// Both arrive here because they were never two facts: one GET, one document,
// one set of rows. live-progress is simply the routing.CapabilityLiveProgress
// row, which is why it no longer has a writer or a compare-to-stored of its
// own.
//
// It is the /props projection (probedCapabilityRows, source llama_cpp_props)
// in front of writeCapabilityRows, which holds the write path itself and every
// guard on it -- see there. The same document's reasoning levels go to
// writeProbedReasoning, which needs the mapping's effective upstream kind
// (routing.EffectiveMappingKind): only a covered kind carries reasoning levels.
func (r *appHealthRunner) applyCapabilityWrite(ctx context.Context, mp routing.ModelMapping, kind string, caps provider.Capabilities, liveProgress string, at time.Time) {
	r.writeCapabilityRows(ctx, mp, probedCapabilityRows(caps, liveProgress, at))
	r.writeProbedReasoning(ctx, mp, kind, caps, at)
}

// writeProbedReasoning stores the reasoning levels one /props document
// reported for a mapping (source llama_cpp_props), with no default: /props
// reports no template default, and a published default means "what runs when
// no effort is requested" -- the gateway would send it -- so it is left empty
// and the backend's own default applies. An operator sets one manually.
//
// It writes nothing when the document carried no reasoning_effort_levels (an
// older llama.cpp: a stored row stays as it is), when the mapping's kind does
// not read chat_template_kwargs (routing.KindUsesChatTemplateKwargs), when the
// probed list is empty on a kind with built-in levels
// (routing.BuiltinReasoningForKind: Strata; a stored row stays), when a
// manual row is on file (the store's rank guard would refuse the write anyway;
// checking first keeps this ~30s pass from issuing it), or when the stored row
// already holds the same levels. Best-effort like writeCapabilityRows.
func (r *appHealthRunner) writeProbedReasoning(ctx context.Context, mp routing.ModelMapping, kind string, caps provider.Capabilities, at time.Time) {
	if !caps.ReasoningProbed || !routing.KindUsesChatTemplateKwargs(kind) {
		return
	}
	levels := caps.ReasoningLevels
	if len(levels) == 0 {
		if _, builtin := routing.BuiltinReasoningForKind(kind); builtin {
			// A kind with documented built-in levels (Strata) keeps them: a
			// probed "no reasoning" row would replace them and drop every
			// effort a client sends it.
			return
		}
	}
	if levels == nil {
		levels = []string{}
	}
	rs := routing.ReasoningSetting{
		Levels:    levels,
		Default:   "",
		Source:    routing.CapabilitySourceLlamaCppProps,
		CheckedAt: at,
	}
	stored, ok, err := r.store.MappingReasoning(ctx, mp.ID)
	if err != nil {
		log.Printf("app health: reasoning read for mapping %s failed: %v", mp.ID, err)
		return
	}
	if ok {
		if routing.CapabilitySourceRank(stored.Source) > routing.CapabilitySourceRank(rs.Source) {
			return // a manual row: the operator's levels win
		}
		if stored.Source == rs.Source && slices.Equal(stored.Levels, rs.Levels) && stored.Default == rs.Default {
			return // unchanged
		}
	}
	if err := r.store.UpsertMappingReasoning(ctx, mp.ID, rs); err != nil {
		log.Printf("app health: reasoning write for mapping %s failed: %v", mp.ID, err)
	}
}

// writeCapabilityRows is this pass's one capability write path: it persists
// the rows a probe of this loop determined for one mapping, after asking
// routing.WritableCapabilityRows which of them may be written. Every probe
// source this loop reads goes through it -- the /props probe
// (applyCapabilityWrite), the stable-diffusion.cpp capability document
// (sdcppCapabilityRows), the audio.cpp model listing
// (audioCppCapabilityRows) and the System One decision probe
// (systemOneCapabilityRows) -- so the guards below hold for each without being
// restated per source.
//
// Structurally identical to writeBackRuntimeCapabilities in
// internal/gateway/agent_ingest.go -- read that function's doc for the full
// reasoning behind every guard, all three of which this pass shares:
//
//   - PRECEDENCE: a probe never overwrites a row a human (manual) or a real
//     measurement (vision_benchmark) established. This ~30s pass re-reads the
//     same document (/props, or sd-server's capability document) forever; it
//     must not be able to talk over the operator. The rule lives in
//     routing.WritableCapabilityRows -- asked here rather than restated, so
//     this pass and the telemetry write-back cannot drift apart on it. That
//     shared helper is also what retired the old vision SYNC onto
//     mp.VisionCapable: with one authoritative row per capability there is
//     no second copy left to converge.
//   - CHANGE DETECTION: an unchanged verdict issues no write, so a steady
//     upstream costs nothing on this cadence.
//   - NO metrics_locked gate: a capability is a property of the upstream
//     build, not a number an operator pins -- see
//     routing.MappingStore.UpsertMappingCapabilities for the argument, and
//     note the table itself carries no such guard to gate against.
//
// Best-effort: a read or write failure is logged and the pass carries on.
// settled reports whether the store now holds what it should for these rows
// (written, already on file, or outranked); it is false only after such a
// failure, for a caller that remembers a settled probe (settleSystemOne) and
// must not remember one whose verdict never landed.
func (r *appHealthRunner) writeCapabilityRows(ctx context.Context, mp routing.ModelMapping, reported []routing.CapabilityRow) (settled bool) {
	if len(reported) == 0 {
		// This probe determined nothing at all -- for /props: no modalities,
		// no chat_template_caps, no live-progress evidence. Returns before
		// the store read, so a body that is not a llama.cpp /props document
		// costs no round trip per mapping per cadence tick.
		return true
	}
	stored, err := r.store.MappingCapabilities(ctx, mp.ID)
	if err != nil {
		log.Printf("app health: capability read for mapping %s failed: %v", mp.ID, err)
		return false
	}
	rows := routing.WritableCapabilityRows(reported, routing.CapabilityRowsByName(stored))
	if len(rows) == 0 {
		return true // already on file, or outranked by a human's / a measurement's verdict
	}
	if err := r.store.UpsertMappingCapabilities(ctx, mp.ID, rows); err != nil {
		log.Printf("app health: capability write-back for mapping %s failed: %v", mp.ID, err)
		return false
	}
	return true
}

// probedCapabilityRows projects ONE probe response onto the store's row shape
// -- the verdicts this probe actually determined, attributed to
// llama_cpp_props and stamped at -- ready for
// routing.WritableCapabilityRows to decide which of them may be written.
// Pure: no I/O, no store access, table-testable on its own.
//
// An undetermined ("") verdict yields NO row, which is how "unknown must
// never overwrite a stored verdict" stops being a rule every writer has to
// remember: "unknown" is the ABSENCE of a row, so there is nothing to write
// for it. caps.Extra carries the capability names llama.cpp reported that
// have no field of their own; each becomes its own row, an implicit "yes" --
// the detector only ever lists a capability it saw asserted.
//
// THE EMISSION ORDER IS LOAD-BEARING, not a formatting choice: rule 0 of
// routing.WritableCapabilityRows keeps the FIRST row for a capability name and
// drops every later one, and caps.Extra can collide with a structured field's
// name (the vocabulary is open -- an upstream may report "vision" in the list
// beside the field). The four named verdicts plus live_progress therefore go
// first and Extra after, so a collision resolves to the STRUCTURED answer;
// reversing the two loops silently hands the open list the last word.
//
// internal/gateway's runtimeSampleCapabilityRows is this function's sibling
// across the internal/gateway <-> cmd/gateway (main) package boundary: each
// projects its OWN probe's answer shape, which is inherently per-source, so
// the projections are separate while the RULES they feed
// (WritableCapabilityRows, LiveProgressCapabilityVerdict) are shared.
func probedCapabilityRows(caps provider.Capabilities, liveProgress string, at time.Time) []routing.CapabilityRow {
	row := func(capability, verdict string) routing.CapabilityRow {
		return routing.CapabilityRow{
			Capability: capability, Verdict: verdict,
			Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: at,
		}
	}
	out := make([]routing.CapabilityRow, 0, 5+len(caps.Extra))
	for _, f := range []struct{ capability, verdict string }{
		{routing.CapabilityVision, caps.Vision},
		{routing.CapabilityVideo, caps.Video},
		{routing.CapabilityAudio, caps.Audio},
		{routing.CapabilityTools, caps.Tools},
		{routing.CapabilityLiveProgress, routing.LiveProgressCapabilityVerdict(liveProgress)},
	} {
		if f.verdict != routing.CapabilityYes && f.verdict != routing.CapabilityNo {
			continue
		}
		out = append(out, row(f.capability, f.verdict))
	}
	for _, name := range caps.Extra {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, row(name, routing.CapabilityYes))
		}
	}
	return out
}

// sdcppCapabilityRows projects ONE stable-diffusion.cpp capability document
// onto the store's row shape: a single routing.CapabilityImage row attributed
// to routing.CapabilitySourceSdcppCapabilities and stamped at, when the
// document answered yes or no, and no row at all otherwise -- "unknown" is
// the absence of a row, exactly as in probedCapabilityRows. Pure: no I/O.
//
// A "no" is a real verdict here, not an absence: supported_modes is
// exhaustive (see provider.SdcppVerdicts), which is what entitles this
// source, unlike the others, to establish image: no.
func sdcppCapabilityRows(v provider.SdcppVerdicts, at time.Time) []routing.CapabilityRow {
	if v.Image != routing.CapabilityYes && v.Image != routing.CapabilityNo {
		return nil
	}
	return []routing.CapabilityRow{{
		Capability: routing.CapabilityImage, Verdict: v.Image,
		Source: routing.CapabilitySourceSdcppCapabilities, CheckedAt: at,
	}}
}

// audioCppCapabilityRows projects what one audio.cpp /v1/models listing says
// about ONE model onto the store's row shape: up to five rows, a
// routing.CapabilitySpeech row, a routing.CapabilityTranscription row, a
// routing.CapabilityTranscriptionStreaming row, a routing.CapabilitySpeechClone
// row and a routing.CapabilitySpeechStreaming row, each attributed to
// routing.CapabilitySourceAudioCppModels and stamped at, and each written only when
// the listing answered yes or no for THAT capability (the streaming and clone rows
// have a second condition, below). No answer is the
// absence of a row -- "unknown" is exactly as in sdcppCapabilityRows -- so one
// unanswered axis never suppresses another. Pure: no I/O.
//
// The empty verdict is the case this guards. provider.AudioCppVerdicts answers
// "" for everything the listing does not say -- the model is not in it
// (the server does not name it in /v1/models), the listing is empty or unreadable, the
// entry carries no task, (streaming) its mode is absent or not one this code knows, or
// the model is no transcriber (transcription streaming) or no synthesiser (speech
// streaming), or (clone) the model is no speech model -- and none of those is a
// statement that the model cannot speak, cannot transcribe, cannot stream or is not a
// clone. A written "no" can switch a model's route off (speech, transcription), pin it
// to the buffered answer (transcription or speech streaming), or mark it a plain
// non-clone synthesiser (speech_clone), so an unknown verdict must never become one.
//
// A "no" is a real verdict where it IS stated: the listing names the
// model's task, so a model present with a task that does not serve the
// capability (an asr model for speech, a tts model for transcription, a music
// model for both) is authoritatively not that kind of model, and an asr model it
// lists with mode offline is authoritatively not a streaming one, which is what
// entitles this source, like sdcpp's, to establish its capabilities' no.
//
// The streaming row is the one the transcription handler reads
// (transcription_handler.go) to choose between relaying stream=true and the
// buffered one-shot; it gates no route (routing.CapabilityTranscriptionStreaming).
// It refines the transcription capability, so it is written only for a model whose
// transcription verdict is yes: a model that does not transcribe (tts, clone, music,
// one the listing gives no task) carries no row on it, not even a "no", whatever
// its streaming verdict says. The parser already states no streaming verdict for such
// a model; this is the same rule held at the row boundary, so a verdict assembled
// elsewhere cannot put a transcription chip on a model that cannot transcribe.
//
// The clone row is the twin of the streaming row, one capability over: it says whether
// a speech model synthesises only in a reference voice (a clone model, yes) or from
// text alone (a plain tts model, no), the distinction the portal chat's speech picker
// needs to keep a model it cannot drive (a clone model with no configured presets, #301)
// out of the list (routing.CapabilitySpeechClone); it gates no route either. It refines
// the speech capability, so it is written only for a model whose speech verdict is yes:
// a model that does not synthesise speech (asr, music, one the listing gives no task)
// carries no row on it, not even a "no", whatever its clone verdict says. Same rule at
// the row boundary: a verdict assembled elsewhere cannot put a clone chip on a model
// that cannot speak.
//
// The speech_streaming row is the streaming row's twin on the synthesiser's side
// (routing.CapabilitySpeechStreaming): the one the speech handler reads to choose
// between relaying stream=true and the buffered one-shot, gating no route. It refines
// the speech capability, so it is written only for a model whose speech verdict is
// yes: a model that does not synthesise speech (asr, music, one the listing gives no
// task) carries no row on it, not even a "no", whatever its verdict says. The parser
// already states no such verdict for such a model; this is the same rule held at the
// row boundary.
func audioCppCapabilityRows(v provider.AudioCppVerdicts, at time.Time) []routing.CapabilityRow {
	var rows []routing.CapabilityRow
	for _, axis := range []struct{ capability, verdict string }{
		{routing.CapabilitySpeech, v.Speech},
		{routing.CapabilityTranscription, v.Transcription},
		{routing.CapabilityTranscriptionStreaming, v.TranscriptionStreaming},
		{routing.CapabilitySpeechClone, v.SpeechClone},
		{routing.CapabilitySpeechStreaming, v.SpeechStreaming},
	} {
		if axis.verdict != routing.CapabilityYes && axis.verdict != routing.CapabilityNo {
			continue
		}
		if axis.capability == routing.CapabilityTranscriptionStreaming && v.Transcription != routing.CapabilityYes {
			continue
		}
		if axis.capability == routing.CapabilitySpeechClone && v.Speech != routing.CapabilityYes {
			continue
		}
		if axis.capability == routing.CapabilitySpeechStreaming && v.Speech != routing.CapabilityYes {
			continue
		}
		rows = append(rows, routing.CapabilityRow{
			Capability: axis.capability, Verdict: axis.verdict,
			Source: routing.CapabilitySourceAudioCppModels, CheckedAt: at,
		})
	}
	return rows
}

// probeSdcppCapabilities is the stable_diffusion_cpp branch of the probe pass
// for ONE application: it reads the sd-server's own capability document and
// writes the image verdict it derives onto the application's active mappings.
//
// The target and the auth context are built exactly as the context-probe
// branch builds them, so the request carries the application's own
// credential and rides the same prober -- in production the Multiplexer,
// whose OpenAI-compatible client runs on the outbound app transport.
//
// A failed probe (unreachable, a non-2xx such as the 404 of a server without
// the document, an unreadable body) states nothing, so it is logged at debug
// level and writes nothing; the next cadence tick asks again. Unlike the
// /props probe there is no immediate retry: a failure clears nothing here, so
// there is no flap for a retry to absorb.
//
// Attribution is the context branch's name rule. A verdict naming its model
// (model.stem) reaches only the mapping whose AppModelName equals that stem --
// model discovery names an sd mapping by /sdapi/v1/sd-models' model_name,
// which equals the stem on the measured server. A named verdict that matches
// no active mapping writes nothing and is logged at debug level, naming the
// app, the stem and the verdict. A verdict naming no model
// reaches every active mapping, because a stable_diffusion_cpp application
// is one endpoint serving one model, so the build that answered serves every
// mapping it owns.
//
// It returns unlanded = true when the document stated a verdict and no active
// mapping received it, named or nameless. The caller then leaves this pass's
// cadence key unstamped, so the next cycle asks again: the mapping is created
// by the same cycle's model_sync reconcile, which runs beside this pass, and
// a pass that lost that race would otherwise wait one full interval before
// the new model's first verdict landed.
//
// The same document also states the image options the loaded model offers
// (samplers, schedulers, output formats, size limits, defaults). Whichever way
// the verdict path ends, cacheSdcppImageOptions reads them with the same target
// and credential into r.imageOptionsRegistry. That is a second GET of the
// document per tick (the verdict decode is strict and the options decode
// lenient, so they are two probes, see provider.SdcppImageOptionsProber); it
// is skipped when the verdict probe already failed with ErrUnavailable, since
// the server did not answer. It never changes the verdict path's outcome.
func (r *appHealthRunner) probeSdcppCapabilities(ctx context.Context, server routing.AIServer, app routing.Application, prober provider.SdcppCapabilitiesProber) (unlanded bool) {
	target := routing.Target{
		Provider: app.Type,
		Endpoint: routing.ApplicationEndpoint(server, app),
		Timeout:  r.probeTimeout,
	}
	// Attach the app's per-app upstream credential to the probe (fail-open).
	token, _ := capture.OpenSecret(r.cipher, app.APIToken)
	pctx := provider.WithUpstreamAuth(ctx, app.APITokenHeader, token)
	v, err := prober.ProbeSdcppCapabilities(pctx, target)
	if !errors.Is(err, provider.ErrUnavailable) {
		// Deferred so every return below -- a verdict decode error, no verdict,
		// a failed mapping read -- still reaches it; the options decode is
		// lenient and may read a document the strict verdict decode refused.
		defer r.cacheSdcppImageOptions(pctx, app, target, prober)
	}
	if err != nil {
		slog.Debug("app health: sdcpp capabilities probe failed", "app_id", app.ID, "error", err)
		return false
	}
	rows := sdcppCapabilityRows(v, r.now())
	if len(rows) == 0 {
		return false // the document stated no verdict: nothing to write, no store round trip
	}
	mappings, err := r.store.MappingsByApplication(ctx, app.ID)
	if err != nil {
		log.Printf("app health: mappings for app %s failed: %v", app.ID, err)
		return false
	}
	matched := false
	for _, mp := range mappings {
		if mp.Status != routing.ServerStatusActive {
			continue
		}
		if v.ModelStem != "" && mp.AppModelName != v.ModelStem {
			continue
		}
		matched = true
		r.writeCapabilityRows(ctx, mp, rows)
	}
	if v.ModelStem != "" && !matched {
		// Fails closed -- no row, so the images gate keeps refusing -- but
		// silently would leave the case undiagnosable: most likely an
		// sd-server whose model.stem differs from the /sdapi/v1/sd-models
		// model_name that discovery named the mapping by.
		slog.Debug("app health: sdcpp capability verdict dropped: no active mapping serves the model it names",
			"app_id", app.ID, "model_stem", v.ModelStem, "image", v.Image)
	}
	return !matched
}

// probeAudioCppModels is the audio_cpp branch of the probe pass for ONE
// application of type routing.ProviderAudioCpp, a static, operator-run audio.cpp
// server: for each of its active mappings it reads audio.cpp's own /v1/models
// listing, derives the speech, transcription, transcription-streaming and
// speech_clone verdicts that listing states for the mapping's model, and writes them
// (audioCppCapabilityRows through writeCapabilityRows, so the precedence and
// change-detection guards hold exactly as for the other probe sources).
//
// THE GATE is the application's type, applied by the caller exactly as for the
// sdcpp pass: every mapping of such an application is an audio.cpp model, so
// there is no per-mapping kind to ask about and no runtime spec to read -- a
// static server has none. (An agent-managed audio.cpp, a server_agent mapping
// whose runtime spec is of kind audio_cpp, is NOT probed here: the agent
// router's /v1/models carries no task, so it could state no verdict. That gap
// is closed agent-side, not here: the agent reads the child's own /v1/models
// and reports the speech, transcription, transcription_streaming, speech_clone and
// speech_streaming verdicts under the same audiocpp_models source, which the gateway's
// agent ingest accepts, so this
// loop deliberately leaves an agent-launched child alone. Its voices are the one thing
// this loop does fetch for it, in a pass of their own: probeAgentVoices.)
//
// The model id handed to the prober is the mapping's AppModelName, the name the
// upstream is addressed by and so the id audio.cpp lists the model under. The
// listing is per SERVER, but the verdict is per MODEL, so each mapping is its
// own probe (one small GET per active mapping per cadence tick) -- unlike
// sdcpp, whose single capability document is one probe per application.
//
// The target and the auth context are built as probeSdcppCapabilities builds
// them: the application's own credential, sealed in the store and opened here,
// fail-open, carried by every mapping's probe.
//
// A failed probe (unreachable, a non-2xx, a 401/403) states nothing, so it
// writes nothing and the next cadence tick asks again; an unknown verdict ("",
// including a model the listing does not name) writes nothing either -- see
// audioCppCapabilityRows. Unlike probeSdcppCapabilities there is no unlanded
// signal to hand back: the mappings are read from the store, not discovered by
// the probe, so there is no mapping a verdict could be waiting for.
//
// The same listing read also says whether the model is LOADED right now, and
// that drives a second, voices step per mapping (cacheAudioCppVoices, #251): a
// loaded speech model (a clone model included, #301) has its voices listed and
// cached on the mapping, which is the only moment audio.cpp can say them (it
// answers for the model it has loaded). The step runs after the capability
// write, on the same verdict, and only through the prober's optional voices
// listing; its failures never touch the verdicts above.
//
// A third, speech params step per mapping (cacheAudioCppSpeechParams, #282) caches the
// `language` request param fact the same verdict carries, for the same loaded speech
// models; unlike the voices step it asks the server for nothing more.
//
// A fourth step per mapping starts the speech rate benchmark (cacheAudioCppSpeechRate,
// #263): a loaded model that streams speech -- a plain one, or a clone model with preset
// voices on file (#306) -- which has no cached output byte rate for the model the listing
// states (its path), has the gateway benchmark it, so a streamed call bills in audio
// seconds and not in the honest audio_bytes fallback, and the portal streams it. The step
// only asks for the benchmark; it never synthesizes.
func (r *appHealthRunner) probeAudioCppModels(ctx context.Context, server routing.AIServer, app routing.Application, prober provider.AudioCppModelsProber) {
	mappings, err := r.store.MappingsByApplication(ctx, app.ID)
	if err != nil {
		log.Printf("app health: mappings for app %s failed: %v", app.ID, err)
		return
	}
	target := routing.Target{
		Provider: app.Type,
		Endpoint: routing.ApplicationEndpoint(server, app),
		Timeout:  r.probeTimeout,
	}
	// Attach the app's per-app upstream credential to the probe (fail-open).
	token, _ := capture.OpenSecret(r.cipher, app.APIToken)
	pctx := provider.WithUpstreamAuth(ctx, app.APITokenHeader, token)
	// The same prober lists voices when it can (the Multiplexer does); one that
	// cannot just skips the voices step.
	lister, _ := prober.(provider.AudioCppVoicesLister)
	for _, mp := range mappings {
		if mp.Status != routing.ServerStatusActive || mp.AppModelName == "" {
			continue
		}
		v, err := prober.ProbeAudioCppModels(pctx, target, mp.AppModelName)
		if err != nil {
			if errors.Is(err, provider.ErrAuthRejected) {
				// Like the context probe: a 401/403 here is a MISCONFIGURED
				// token, not "cannot determine" -- the gateway holds the
				// credential. It repeats each failing cycle by design; it is
				// the operator signal and stops when the token is fixed.
				log.Printf("app health: audio.cpp models probe for app %s model %q rejected by the upstream (401/403): check the application's API token", app.ID, mp.AppModelName)
			} else {
				slog.Debug("app health: audio.cpp models probe failed", "app_id", app.ID, "model", mp.AppModelName, "error", err)
			}
			continue
		}
		r.writeCapabilityRows(ctx, mp, audioCppCapabilityRows(v, r.now()))
		r.cacheAudioCppVoices(pctx, lister, target, mp, v)
		r.cacheAudioCppSpeechParams(ctx, mp, v)
		r.cacheAudioCppSpeechRate(ctx, server, app, mp, v)
	}
}

// audioCppVoicesWanted reports whether the voices of the model this probe
// observed are worth asking for: the listing states it LOADED right now, and it
// is a speech model -- (speech, yes), taken from the same listing read.
//
// Loaded is strict because audio.cpp answers /v1/audio/voices for the model it
// has loaded and ignores which one is asked for, so asking while the mapping's
// model is not the loaded one would attribute another model's voices to it. A
// model that does not synthesise speech (asr, music, an unstated task) has no
// voices at all.
//
// A clone model (speech_clone, yes) is NOT excluded (#301): the listing is
// task-independent and names the model's configured voice_presets whatever it
// is, so a clone model that has presets gets them cached like any other. It is
// still driven by a reference recording when it has none, and that case is
// carried by the listing itself: a clone model with no presets caches an EMPTY
// list, which is what keeps it hidden from the pickers (the readers offer a
// clone model only when this list is non-empty, routing.CapabilityRowsOfferableTTS),
// so the fetch needs no clone term here.
//
// The fresh verdict is the gate and not the stored capability rows: this pass
// is the one writing them, so it reads its own tick's answer without a store
// read, and an operator's manual override of a row only narrows what the voice
// picker offers (it re-checks the stored verdict on read), never what is cached.
//
// The same gate also decides the speech params step (cacheAudioCppSpeechParams), not
// only the voices one: the `language` fact is cached for exactly the models whose voices
// are, for the same reasons (loaded, so the entry is the model the server answers for),
// which since #301 includes a clone model.
func audioCppVoicesWanted(v provider.AudioCppVerdicts) bool {
	return v.Loaded && v.Speech == routing.CapabilityYes
}

// mappingBackoff is a cross-tick memory of which mappings a per-mapping step of
// the audio passes should leave alone for a while (the System One decision pass
// holds a fourth, systemOneBackoff, keyed by systemOneProbeKey). The audio passes
// hold three: the
// voices one (voicesBackoff), so that a server that does not serve the voices
// listing (an older audio.cpp, a proxy without the route) is not asked once per
// loaded tts mapping per health tick for as long as the model stays loaded; the
// speech rate one (speechRateBackoff), so that a benchmark that produced no rate
// is not started once per tick; and the speech params one (speechParamsBackoff),
// the agent pass's /v1/models pull, the same shape as the voices one. A window is
// opened for THAT mapping, and a success, or the model leaving the set the step
// applies to (an unload, a reload, a task change), clears it, so a reload retries
// at once.
//
// The audio.cpp passes (static and agent-launched) run one goroutine per
// application, so the memory is mutex-guarded. It is keyed by mapping id and
// bounded by the mappings that ever opened a window: an expired entry is swept
// whenever a new one is opened. The zero value is ready to use, which is how the
// tests build their runners.
type mappingBackoff struct {
	mu    sync.Mutex
	until map[string]time.Time
}

// active reports whether mappingID is inside a back-off window at now.
func (b *mappingBackoff) active(mappingID string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	until, ok := b.until[mappingID]
	return ok && now.Before(until)
}

// start opens a window for mappingID ending at until, dropping every entry
// whose window has already ended.
func (b *mappingBackoff) start(mappingID string, now, until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until == nil {
		b.until = make(map[string]time.Time)
	}
	for id, end := range b.until {
		if !now.Before(end) {
			delete(b.until, id)
		}
	}
	b.until[mappingID] = until
}

// clear ends mappingID's window, if it has one.
func (b *mappingBackoff) clear(mappingID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.until, mappingID)
}

// cacheAudioCppVoices is the voices step of probeAudioCppModels for ONE mapping,
// run with the verdict that mapping's /v1/models probe just returned: when the
// model is observed loaded and is a speech one (audioCppVoicesWanted), it
// asks the server's voice listing and stores the names (fetchAndCacheVoices,
// which holds the write policy). A mapping whose model is not observed loaded is
// never asked, so a row is only ever written from the model the server answered
// for.
//
// A nil lister (a prober that cannot list voices) skips the step. Best-effort:
// every failure is logged and the pass carries on.
func (r *appHealthRunner) cacheAudioCppVoices(ctx context.Context, lister provider.AudioCppVoicesLister, target routing.Target, mp routing.ModelMapping, v provider.AudioCppVerdicts) {
	if lister == nil {
		return
	}
	if !audioCppVoicesWanted(v) {
		r.voicesBackoff.clear(mp.ID)
		return
	}
	r.fetchAndCacheVoices(ctx, lister, target, mp)
}

// fetchAndCacheVoices asks lister for the voices of mp's model at target and
// stores the names with writeVoicesCache. It is the one fetch-and-write step of
// both voices passes -- the static audio.cpp server's (cacheAudioCppVoices) and
// the agent-launched child's (probeAgentVoices) -- so they share one write
// policy, which is what keeps the cache trustworthy:
//   - a listing that SUCCEEDS is written, a genuine empty one included -- "the
//     model has no voices" is a fact worth caching -- through writeVoicesCache,
//     which writes only on a change, so a steady server costs no write per tick;
//   - a listing that FAILS (transport, non-2xx, an undecodable body, the agent
//     router's 404 for a child that is no longer running) writes nothing: the
//     row already on file is the last known good, and a failed read says nothing
//     about the voices. It also opens a back-off for the mapping (voicesBackoff).
//
// The caller has already decided the mapping is worth asking (the model is
// observed loaded and is a speech one); this step only skips a mapping inside
// a back-off window. Best-effort: every failure is logged and the pass carries
// on.
func (r *appHealthRunner) fetchAndCacheVoices(ctx context.Context, lister provider.AudioCppVoicesLister, target routing.Target, mp routing.ModelMapping) {
	now := r.now()
	if r.voicesBackoff.active(mp.ID, now) {
		return
	}
	voices, err := lister.ListVoices(ctx, target, mp.AppModelName)
	if err != nil {
		r.voicesBackoff.start(mp.ID, now, now.Add(audioCppVoicesBackoff))
		slog.Debug("app health: audio.cpp voices listing failed", "mapping_id", mp.ID, "model", mp.AppModelName, "error", err)
		return
	}
	r.voicesBackoff.clear(mp.ID)
	if _, err := r.writeVoicesCache(ctx, mp.ID, voices); err != nil {
		log.Printf("app health: voices cache write for mapping %s failed: %v", mp.ID, err)
	}
}

// cacheAudioCppSpeechParams is the speech params step of probeAudioCppModels for ONE
// mapping (#282), run with the verdict that mapping's /v1/models probe just returned:
// when the model is observed loaded and is a speech one (audioCppVoicesWanted, the
// voices step's gate), the `language` fact that same listing read carried
// (AcceptsLanguage, LanguageDefault) is stored on the mapping with
// writeSpeechLanguageCache, so the composer can offer the language control after the
// model is unloaded.
//
// Unlike the voices step it makes no request of its own: the fact rides the verdict, so
// there is no fetch to fail and no back-off. A listing read that FAILS never reaches it
// (probeAudioCppModels moves on to the next mapping), which is what keeps the row on
// file the last fact learned while the model was loaded; a mapping whose model is not
// observed loaded and speech writes nothing and leaves that row alone, because an
// unloaded model's listing entry is not the model the server answers for. Best-effort: a
// store failure is logged and the pass carries on.
func (r *appHealthRunner) cacheAudioCppSpeechParams(ctx context.Context, mp routing.ModelMapping, v provider.AudioCppVerdicts) {
	if !audioCppVoicesWanted(v) {
		return
	}
	if _, err := r.writeSpeechLanguageCache(ctx, mp.ID, v.AcceptsLanguage, v.LanguageDefault); err != nil {
		log.Printf("app health: speech language cache write for mapping %s failed: %v", mp.ID, err)
	}
}

// probeAgentVoices is the agent-launched audio.cpp child's voices pass for ONE
// server_agent application on a server whose agent declared
// gateway.RuntimeVoicesFeature (#251): the twin of cacheAudioCppVoices for the
// children the gateway cannot reach directly. audio.cpp lists a model's voices
// only while the model is loaded, and the child listens on a loopback port of
// the agent's host, so the fetch goes through the agent router's Status-only
// GET /upstream/<model>/v1/audio/voices, which never starts a child.
//
// A mapping is asked only when ALL of these hold, each strict because the route
// answers 404 for a child that is not running and a wrong guess is a wasted
// request, or voices attributed to the wrong thing:
//   - its model is in the loaded set (r.loaded.LoadedAppModels, the agent's own
//     report), so a cold child is never asked, let alone started;
//   - its runtime spec is of kind audio.cpp (routing.EffectiveRuntimeSpecType),
//     because the router would forward the GET to any running child;
//   - its stored verdicts make it a speech model (routing.CapabilityRowsSpeech:
//     the same rule as audioCppVoicesWanted, a clone model included (#301), read
//     from the rows the agent reported (source audiocpp_models) instead of a fresh
//     listing, because an agent-launched child is not asked for its /v1/models by
//     the gateway; what the voices endpoint offers is decided at read time from
//     the cached listing, so a clone child with no presets is cached as empty and
//     stays hidden there).
//
// The caller has already required the agent's runtime_voices declaration: it is
// fail-closed, because an older router never serves the route and answers a 404
// (runtime.upstream_endpoint_not_allowed from 0.7.0 on, runtime.model_not_managed
// before 0.7.0), so the read cannot succeed there. A runtime-spec or capability read
// that FAILS leaves the mapping unasked for this tick for the same reason: what
// the child is cannot be told.
//
// The target is <router base>/upstream/<model>, to which the lister appends
// /v1/audio/voices. The credential is per MAPPING, exactly as in the context
// probe's {model} branch (issue #58): routing.SpecUpstreamAuth resolves the
// SEALED token and header off the mapping's spec (the app's own credential only
// for a spec in "app" mode), OpenSecret opens it, and the router forwards it to
// the child verbatim.
//
// The write policy is fetchAndCacheVoices's, shared with the static pass: a
// success (a genuine empty one included) is written when it changed, a failure --
// the router's 404 for a child that stopped after the agent's report among them
// -- keeps the row on file and opens a back-off. A mapping leaving the loaded or
// speech set clears its back-off, so a reload is asked at once.
//
// The same eligible set -- running, audio.cpp, speech -- is where two more steps for an
// agent-launched child run. The speech-language pull (fetchAndCacheSpeechParams, #282) is
// a second passthrough read, GET /upstream/<model>/v1/models, gated on its own
// RuntimeModelParamsFeature (fail-closed, its own route) and folded into this loop so it
// reuses the eligibility without a second capabilities read; it writes only the `language`
// fact, the verdicts arriving by telemetry instead. The speech rate step
// (cacheAgentSpeechRate, #263) has a child whose stored speech_streaming verdict is yes
// benchmark its output byte rate when none is cached for the launch spec it runs under;
// a clone child is benchmarked too once the voices step above has cached presets for it
// (agentSpeechRateWanted, #306), and one with none stays out.
// Both start no child, for the same reason the voices route does not: only a running one
// is asked.
func (r *appHealthRunner) probeAgentVoices(ctx context.Context, server routing.AIServer, app routing.Application, lister provider.AudioCppVoicesLister) {
	specs, err := r.store.RuntimeSpecsByApplication(ctx, app.ID)
	if err != nil {
		log.Printf("app health: runtime specs for app %s failed: %v (no agent voices cached this tick)", app.ID, err)
		return
	}
	mappings, err := r.store.MappingsByApplication(ctx, app.ID)
	if err != nil {
		log.Printf("app health: mappings for app %s failed: %v", app.ID, err)
		return
	}
	specByMapping := make(map[string]routing.RuntimeSpec, len(specs))
	for _, sp := range specs {
		specByMapping[sp.MappingID] = sp
	}
	loadedSet := make(map[string]struct{})
	for _, name := range r.loaded.LoadedAppModels(app.ID, server.ID) {
		loadedSet[name] = struct{}{}
	}
	// The speech-language pull (#282) is the second passthrough read folded into
	// this same eligible-mapping loop -- GET /upstream/<model>/v1/models through
	// the agent router -- so it reuses the set agentVoiceProbeSpec already decides
	// (no second per-mapping capabilities read). It is gated on its OWN feature,
	// computed once here, NOT folded under the voices flag: an older router can
	// serve the voices route but not /v1/models, and the pull must be fail-closed
	// on positive evidence of ITS route (RuntimeModelParamsFeature) or it would
	// add silent 404 traffic each tick. Checking it here rather than at the caller
	// is safe because the feature registry is append-only, so runtime_model_params
	// (0.13.0) implies runtime_voices (0.11.0): whenever the params pull could
	// apply, this voices-gated pass is already running. The Multiplexer that lists
	// voices also probes /v1/models, so the lister type-asserts to the prober (nil
	// when it cannot, which simply skips the pull).
	paramsProber, _ := lister.(provider.AudioCppModelsProber)
	pullParams := paramsProber != nil && hasAgentFeature(r.agents, server.ID, gateway.RuntimeModelParamsFeature)
	for _, mp := range mappings {
		spec, rows, ask := r.agentVoiceProbeSpec(ctx, mp, specByMapping, loadedSet)
		if !ask {
			continue
		}
		specToken, header := routing.SpecUpstreamAuth(spec, app)
		token, _ := capture.OpenSecret(r.cipher, specToken)
		pctx := provider.WithUpstreamAuth(ctx, header, token)
		target := routing.Target{
			Provider: app.Type,
			Endpoint: routing.ApplicationEndpoint(server, app) + provider.ExpandModelPath(routing.AgentRouterUpstreamPath, mp.AppModelName),
			Timeout:  r.probeTimeout,
		}
		r.fetchAndCacheVoices(pctx, lister, target, mp)
		if pullParams {
			r.fetchAndCacheSpeechParams(pctx, paramsProber, target, mp)
		}
		r.cacheAgentSpeechRate(ctx, server, app, mp, spec, rows)
	}
}

// fetchAndCacheSpeechParams is the speech-language pull of probeAgentVoices for ONE
// running agent-launched audio.cpp child (#282), the twin of cacheAudioCppSpeechParams
// for a child whose /v1/models the gateway cannot read directly: it pulls the listing
// through the agent router (ProbeAudioCppModels against the <router base>/upstream/<model>
// target the voices fetch already built) and writes ONLY the `language` fact it carries
// (AcceptsLanguage, LanguageDefault) with writeSpeechLanguageCache. It never writes the
// speech/transcription/clone/streaming verdicts that read also returns: those arrive via
// telemetry under source audiocpp_models, and re-writing them here would double-write the
// same fact under a different provenance.
//
// It is modelled on fetchAndCacheVoices and shares that write policy, because unlike the
// static speech-params step this is a separate passthrough read that can fail: a read that
// SUCCEEDS writes the fact change-only (accepts:false is a real value) and clears the
// back-off; a read that FAILS (the router's 404 for a child that stopped after the agent's
// report among them) writes nothing -- the row on file is the last known good, learned
// while the model was loaded -- and opens speechParamsBackoff so the pull is not retried
// every tick. A mapping leaving the eligible set clears the back-off (agentVoiceProbeSpec),
// so a reload is pulled at once. Best-effort: every failure is logged and the pass carries
// on.
func (r *appHealthRunner) fetchAndCacheSpeechParams(ctx context.Context, prober provider.AudioCppModelsProber, target routing.Target, mp routing.ModelMapping) {
	now := r.now()
	if r.speechParamsBackoff.active(mp.ID, now) {
		return
	}
	v, err := prober.ProbeAudioCppModels(ctx, target, mp.AppModelName)
	if err != nil {
		r.speechParamsBackoff.start(mp.ID, now, now.Add(audioCppVoicesBackoff))
		slog.Debug("app health: agent audio.cpp model params pull failed", "mapping_id", mp.ID, "model", mp.AppModelName, "error", err)
		return
	}
	r.speechParamsBackoff.clear(mp.ID)
	if _, err := r.writeSpeechLanguageCache(ctx, mp.ID, v.AcceptsLanguage, v.LanguageDefault); err != nil {
		log.Printf("app health: speech language cache write for mapping %s failed: %v", mp.ID, err)
	}
}

// agentVoiceProbeSpec decides whether probeAgentVoices should ask ONE mapping for its voices
// this tick and, if so, returns the audio.cpp runtime spec to probe it with (ask == true).
// The guard chain is strict because the agent router answers 404 for a child that is not
// running, so a wrong guess is a wasted request or voices attributed to the wrong thing: the
// mapping must be active with an app model name, carry an audio.cpp runtime spec, be in the
// loaded set, and have stored verdicts that make it a speech model (a clone model
// included, #301: its configured voice_presets are listed like any other model's).
//
// A mapping that has left the loaded set or the speech set has its back-offs cleared (the
// voices one, the speech rate one and the speech params one), so a later reload is asked at
// once. A runtime-spec miss or a capability read that FAILS leaves the mapping unasked this
// tick without clearing a back-off: what the child is cannot be told, the same reason the
// caller requires the agent's runtime_voices declaration.
//
// The capability rows it read are returned with the spec: the caller's speech rate step
// (cacheAgentSpeechRate) needs the stored speech_streaming and clone verdicts from the same
// read, and decides by them (agentSpeechRateWanted, with the voices cache for a clone model).
func (r *appHealthRunner) agentVoiceProbeSpec(ctx context.Context, mp routing.ModelMapping, specByMapping map[string]routing.RuntimeSpec, loadedSet map[string]struct{}) (routing.RuntimeSpec, []routing.CapabilityRow, bool) {
	if mp.Status != routing.ServerStatusActive || mp.AppModelName == "" {
		return routing.RuntimeSpec{}, nil, false
	}
	spec, ok := specByMapping[mp.ID]
	if !ok || routing.EffectiveRuntimeSpecType(spec) != routing.RuntimeSpecTypeAudioCpp {
		return routing.RuntimeSpec{}, nil, false
	}
	if _, loaded := loadedSet[mp.AppModelName]; !loaded {
		r.voicesBackoff.clear(mp.ID)
		r.speechRateBackoff.clear(mp.ID)
		r.speechParamsBackoff.clear(mp.ID)
		return routing.RuntimeSpec{}, nil, false
	}
	rows, err := r.store.MappingCapabilities(ctx, mp.ID)
	if err != nil {
		slog.Debug("app health: capabilities for the agent voices pass failed", "mapping_id", mp.ID, "error", err)
		return routing.RuntimeSpec{}, nil, false
	}
	if !routing.CapabilityRowsSpeech(rows) {
		r.voicesBackoff.clear(mp.ID)
		r.speechRateBackoff.clear(mp.ID)
		r.speechParamsBackoff.clear(mp.ID)
		return routing.RuntimeSpec{}, nil, false
	}
	return spec, rows, true
}

// writeVoicesCache is the one writer of a mapping's voices cache row (#251),
// shared by every pass that learns a model's voices (the static audio.cpp pass
// and the agent-child pass, both through fetchAndCacheVoices). It stores the
// voices as a NORMALIZED payload and writes only when that differs from the row
// on file, so a pass that runs every health tick costs a store read, not a
// write, while nothing changes.
//
// Normalized means: the names deduplicated and sorted bytewise, blank ones
// dropped, each other name kept verbatim (the server matches a voice name
// exactly, so no trimming or case folding), encoded as a JSON array -- "[]" for
// no voices, never "null". The compare is on that canonical text, so a server
// that merely re-orders or repeats its names does not flap the row, and a row
// written in some other layout is rewritten once to the canonical one.
//
// An empty voices slice is a real value and is written like any other: the caller
// passes it only after a SUCCESSFUL listing, which is what makes "fetched, and
// the model has none" different from "never asked" (no row). A FAILED listing
// must never reach this function -- see cacheAudioCppVoices -- or it would erase
// the last known good.
//
// changed reports whether a row was written. A read or write failure is returned
// as an error with changed=false; the caller logs it and carries on.
func (r *appHealthRunner) writeVoicesCache(ctx context.Context, mappingID string, voices []provider.Voice) (changed bool, err error) {
	payload, err := voicesCachePayload(voices)
	if err != nil {
		return false, err
	}
	rows, err := r.store.ModelMappingCache(ctx, mappingID, routing.ModelMappingCacheVoices)
	if err != nil {
		return false, fmt.Errorf("read the voices cache: %w", err)
	}
	for _, row := range rows {
		if row.ScopeKey == "" && row.Payload == payload {
			return false, nil
		}
	}
	if err := r.store.UpsertModelMappingCache(ctx, routing.ModelMappingCacheRow{
		MappingID: mappingID, CacheType: routing.ModelMappingCacheVoices, ScopeKey: "",
		Payload: payload, UpdatedAt: r.now(),
	}); err != nil {
		return false, fmt.Errorf("write the voices cache: %w", err)
	}
	// A clone model's presets decide whether the automatic audio benchmark can measure it,
	// so a mapping that benchmark had settled is asked about again (audioBenchmarkSettled).
	r.audioBenchmarkSettled.remove(audioBenchmarkSettledKey(mappingID, false))
	r.audioBenchmarkSettled.remove(audioBenchmarkSettledKey(mappingID, true))
	return true, nil
}

// voicesCachePayload is the canonical stored form of a voice list: see
// writeVoicesCache.
func voicesCachePayload(voices []provider.Voice) (string, error) {
	names := make([]string, 0, len(voices))
	seen := make(map[string]struct{}, len(voices))
	for _, v := range voices {
		if strings.TrimSpace(v.Name) == "" {
			continue
		}
		if _, dup := seen[v.Name]; dup {
			continue
		}
		seen[v.Name] = struct{}{}
		names = append(names, v.Name)
	}
	slices.Sort(names)
	payload, err := json.Marshal(names)
	if err != nil {
		return "", fmt.Errorf("encode the voices payload: %w", err)
	}
	return string(payload), nil
}

// writeSpeechLanguageCache is the one writer of a mapping's speech_language cache row
// (#282): the fact "does the model accept a `language` request param, and what does it
// default to", as routing.SpeechLanguagePayload encodes it. It follows writeVoicesCache's
// write policy -- the row on file is read and the write happens only when its payload
// differs, so a pass that runs every health tick costs a store read, not a write, while
// nothing changes -- and a row in some other layout for the same fact is rewritten once
// to the canonical one.
//
// accepts:false is a real value and is written like any other (a loaded model that
// declares no language param, which the composer reads as "offer no control" rather
// than "never asked"). The caller passes only a fact read from a model observed loaded
// -- see cacheAudioCppSpeechParams -- so an unloaded or failed read never reaches here
// to erase the last known good.
//
// changed reports whether a row was written. A read or write failure is returned as an
// error with changed=false; the caller logs it and carries on.
func (r *appHealthRunner) writeSpeechLanguageCache(ctx context.Context, mappingID string, accepts bool, def string) (changed bool, err error) {
	payload := routing.SpeechLanguagePayload(accepts, def)
	rows, err := r.store.ModelMappingCache(ctx, mappingID, routing.ModelMappingCacheSpeechLanguage)
	if err != nil {
		return false, fmt.Errorf("read the speech language cache: %w", err)
	}
	for _, row := range rows {
		if row.ScopeKey == "" && row.Payload == payload {
			return false, nil
		}
	}
	if err := r.store.UpsertModelMappingCache(ctx, routing.ModelMappingCacheRow{
		MappingID: mappingID, CacheType: routing.ModelMappingCacheSpeechLanguage, ScopeKey: "",
		Payload: payload, UpdatedAt: r.now(),
	}); err != nil {
		return false, fmt.Errorf("write the speech language cache: %w", err)
	}
	return true, nil
}

// audioCppSpeechRateWanted reports whether the model this probe observed is a
// target of the speech rate benchmark (#263): the listing states it LOADED right
// now, a speech model -- (speech, yes) -- that STREAMS it, (speech_streaming, yes),
// and that the benchmark can synthesize: a plain tts model, or (#306) a clone model
// with a preset voice to name. hasPresets is the voices cache's answer for the mapping
// (routing.FirstPresetVoice != ""), and it matters to a clone model alone. Everything but
// that comes from the fresh verdict, like audioCppVoicesWanted, without a store read.
//
// Streaming is what narrows it below the manual benchmark: the rate is read only by
// the streamed call's billing, so a model that answers one-shot has no use for it,
// and the unknown verdict ("") is no statement that it streams. Loaded is strict
// because the benchmark synthesizes, and asking a static server to synthesize with
// a model it does not have loaded could make it swap the model another client is
// using. A clone model with no preset stays out because the benchmark skips it (a
// request that names no voice 500s without a reference), so triggering it would only
// repeat a refusal. This is routing.CapabilityRowsOfferableTTS, the rule the benchmark's
// own skip decision (speechBenchmarkSkip) shares, so the loop asks exactly where the
// benchmark will run.
func audioCppSpeechRateWanted(v provider.AudioCppVerdicts, hasPresets bool) bool {
	return v.Loaded && v.Speech == routing.CapabilityYes && v.SpeechStreaming == routing.CapabilityYes &&
		(v.SpeechClone != routing.CapabilityYes || hasPresets)
}

// audioCppStreamingClone reports whether the model this probe observed is the one shape whose
// rate target-ness depends on the voices cache: loaded, speech, streaming and a clone model.
// Nothing else needs the cache (a plain streaming model is a target without it, every other
// model is none with or without it), so cacheAudioCppSpeechRate reads it only here and a
// plain model pays no extra read.
func audioCppStreamingClone(v provider.AudioCppVerdicts) bool {
	return v.Loaded && v.Speech == routing.CapabilityYes && v.SpeechStreaming == routing.CapabilityYes &&
		v.SpeechClone == routing.CapabilityYes
}

// cachedHasPresets reports whether a mapping's voices cache lists at least one preset voice
// (routing.FirstPresetVoice != ""): the one answer to "does this clone model have presets" that
// both rate gates and the benchmark's partition (speechBenchmarkPresetVoice) share. It reads the
// CACHE, never the list a voices step fetched this tick: that step returns nothing, skips
// itself under its back-off and writes nothing on a failed listing, so the fetched list is not
// reliably in hand -- and a gate that followed it would disagree with the partition, which can
// only see the cache. An error is returned as one: whether the model has presets is then unknown,
// and the callers do nothing this tick rather than guess.
func (r *appHealthRunner) cachedHasPresets(ctx context.Context, mappingID string) (bool, error) {
	rows, err := r.store.ModelMappingCache(ctx, mappingID, routing.ModelMappingCacheVoices)
	if err != nil {
		return false, fmt.Errorf("read the voices cache: %w", err)
	}
	return routing.FirstPresetVoice(rows) != "", nil
}

// cacheAudioCppSpeechRate is the speech rate step of probeAudioCppModels for ONE
// mapping, run with the verdict that mapping's /v1/models probe just returned: when
// the model is a target (audioCppSpeechRateWanted) it settles the mapping's cached
// output byte rate against the model file the listing states (ensureSpeechRate). A
// mapping that is not a target has its back-off cleared, so a reload is asked at
// once, and nothing else is touched.
//
// A streaming clone model is a target only with presets on file, which the voices
// cache says (cachedHasPresets): it is read for that shape alone. The voices step ran
// just before on the same tick, so a model that was just listed is on file. A cache
// that cannot be read leaves the mapping alone for this tick -- neither started nor
// cleared: whether the model has presets is unknown, and a back-off an earlier tick
// opened is not a store hiccup's to reset.
func (r *appHealthRunner) cacheAudioCppSpeechRate(ctx context.Context, server routing.AIServer, app routing.Application, mp routing.ModelMapping, v provider.AudioCppVerdicts) {
	hasPresets := false
	if audioCppStreamingClone(v) {
		var err error
		if hasPresets, err = r.cachedHasPresets(ctx, mp.ID); err != nil {
			slog.Debug("app health: voices cache read for the speech rate step failed", "mapping_id", mp.ID, "error", err)
			return
		}
	}
	if !audioCppSpeechRateWanted(v, hasPresets) {
		r.speechRateBackoff.clear(mp.ID)
		return
	}
	r.ensureSpeechRate(ctx, server, app, mp, v.Path)
}

// cacheAgentSpeechRate is the speech rate step of probeAgentVoices for ONE running
// agent-launched audio.cpp child, the twin of cacheAudioCppSpeechRate for a child the
// gateway cannot read the listing of. It rides the voices pass's eligibility -- the
// child is running (the agent's own report), its runtime spec is of kind audio.cpp --
// and so never starts a cold child: the benchmark synthesizes, and a child the agent
// reported stopped would be started by it. Whether it is a target comes from
// the stored rows probeAgentVoices already read (agentSpeechRateWanted), since the
// agent reports a child's verdicts under source audiocpp_models; the identity is a
// fingerprint of the launch spec (agentSpecIdentity), the one thing the gateway can
// see of which model a child serves.
//
// A streaming clone child is a target only with presets on file, which the voices cache
// says (cachedHasPresets, read for that shape alone, and written by the voices fetch the
// pass ran just before); a cache that cannot be read leaves the child alone this tick,
// back-off untouched, as in the static step.
//
// Because it rides that pass it shares the pass's gates: the agent must declare
// runtime_voices (gateway.RuntimeVoicesFeature) and the prober must list voices. Both
// hold for every agent that can state a speech_streaming verdict at all, since the
// voices route arrived with agent 0.11.0 and the verdict with 0.11.1.
func (r *appHealthRunner) cacheAgentSpeechRate(ctx context.Context, server routing.AIServer, app routing.Application, mp routing.ModelMapping, spec routing.RuntimeSpec, rows []routing.CapabilityRow) {
	hasPresets := false
	if agentStreamingClone(rows) {
		var err error
		if hasPresets, err = r.cachedHasPresets(ctx, mp.ID); err != nil {
			slog.Debug("app health: voices cache read for the agent speech rate step failed", "mapping_id", mp.ID, "error", err)
			return
		}
	}
	if !agentSpeechRateWanted(rows, hasPresets) {
		r.speechRateBackoff.clear(mp.ID)
		return
	}
	r.ensureSpeechRate(ctx, server, app, mp, agentSpecIdentity(spec))
}

// agentSpeechRateWanted is audioCppSpeechRateWanted for stored rows: an offerable tts model
// (routing.CapabilityRowsOfferableTTS: a plain one, or a clone model with presets, which
// hasPresets says, #306) whose speech_streaming verdict is yes. The caller has already
// required the child to be running.
func agentSpeechRateWanted(rows []routing.CapabilityRow, hasPresets bool) bool {
	return routing.CapabilityRowsOfferableTTS(rows, hasPresets) &&
		routing.CapabilityRowsByName(rows)[routing.CapabilitySpeechStreaming].Verdict == routing.CapabilityYes
}

// agentStreamingClone is audioCppStreamingClone for stored rows: speech, streaming and a clone
// model, the one shape that needs the voices cache to be told a target.
func agentStreamingClone(rows []routing.CapabilityRow) bool {
	byName := routing.CapabilityRowsByName(rows)
	return byName[routing.CapabilitySpeech].Verdict == routing.CapabilityYes &&
		byName[routing.CapabilitySpeechClone].Verdict == routing.CapabilityYes &&
		byName[routing.CapabilitySpeechStreaming].Verdict == routing.CapabilityYes
}

// agentSpecIdentity is the identity the speech rate step records for an agent-launched
// child: a short fingerprint of what the gateway tells the agent to launch -- the
// binary, its arguments, its environment (placeholders, never secret values), the config
// files it is handed and the working directory. A change to any of them can change which
// model the child serves behind the same app model name, which is the hot swap the rate
// must follow; everything else in the spec (ports, timeouts, pinning, admin state, the
// credential) cannot, and must not cost a benchmark. A fingerprint that changes without
// the model changing only re-derives an unchanged rate.
//
// Each field is length-prefixed, so no two different field splits hash alike.
func agentSpecIdentity(spec routing.RuntimeSpec) string {
	h := sha256.New()
	for _, field := range []string{spec.Binary, spec.Args, spec.Env, spec.ConfigFiles, spec.WorkDir} {
		fmt.Fprintf(h, "%d:%s;", len(field), field)
	}
	return "launch:" + hex.EncodeToString(h.Sum(nil))[:16]
}

// ensureSpeechRate is the one decision of the speech rate step, shared by both audio
// passes (#263): for a mapping that is a target (the caller checked loaded, streaming, and
// plain or a clone model with presets), start the speech rate benchmark through r.speechRate when the mapping has
// no usable cached output byte rate, or has one that was measured under another model.
// It never synthesizes itself -- r.speechRate only starts the gateway's async benchmark --
// and with no trigger wired it does nothing at all.
//
// identity is the loaded-model identity the caller observed ("" when it observed none).
// The streamed call's billing reads the rate as a plain decimal and never the identity;
// the benchmark records the identity beside the rate (as the companion row
// routing.ModelMappingCacheOutputByteRateModel) only once the rate is written, and this
// step compares them. The cases, by what is stored:
//
//   - no usable rate (none, empty, unparseable: routing.ParseOutputByteRate): start the
//     benchmark, unless one was started lately (speechRateBackoff) -- a failed benchmark
//     is retried after speechRateRetryBackoff, not every tick;
//   - a usable rate and no identity observed: nothing to compare, so nothing to do -- an
//     unstated identity is never taken for a change;
//   - a usable rate whose recorded identity is the observed one: current, nothing to do;
//     the back-off ends, the benchmark having delivered;
//   - a usable rate with no recorded identity: one a manual benchmark cached, which knows
//     none. The observed identity is adopted (recorded, no benchmark) so a LATER change is
//     detected;
//   - a usable rate recorded under another identity: the model behind the mapping changed
//     (which no rename invalidation sees), so the rate is of a different model. It is
//     invalidated at once -- an empty payload, which billing reads as no rate, so a streamed
//     call bills the honest audio_bytes and not a wrong audio_second -- and the benchmark is
//     started to derive the new one, whatever back-off an earlier trigger opened: a changed
//     model is not a retry.
//
// A back-off opens only when the gateway reports it started a run; a trigger that started
// none (a busy server, the idle gate, a mapping that is not a target) is asked again on the
// next tick. Every store failure is best-effort: logged, and the step carries on or stops
// without guessing (a cache that cannot be read is neither "no rate" nor a changed model).
func (r *appHealthRunner) ensureSpeechRate(ctx context.Context, server routing.AIServer, app routing.Application, mp routing.ModelMapping, identity string) {
	if r.speechRate == nil {
		return
	}
	now := r.now()
	haveRate, recorded, err := r.storedSpeechRate(ctx, mp.ID)
	if err != nil {
		slog.Debug("app health: speech rate cache read failed", "mapping_id", mp.ID, "error", err)
		return
	}
	switch {
	case !haveRate:
		if r.speechRateBackoff.active(mp.ID, now) {
			return
		}
	case identity == "" || recorded == identity:
		r.speechRateBackoff.clear(mp.ID)
		return
	case recorded == "":
		r.speechRateBackoff.clear(mp.ID)
		if err := r.upsertSpeechRateCache(ctx, mp.ID, routing.ModelMappingCacheOutputByteRateModel, identity); err != nil {
			log.Printf("app health: could not adopt the model identity of mapping %s's output byte rate: %v", mp.ID, err)
		}
		return
	default:
		r.speechRateBackoff.clear(mp.ID)
		if err := r.upsertSpeechRateCache(ctx, mp.ID, routing.ModelMappingCacheOutputByteRate, ""); err != nil {
			log.Printf("app health: could not invalidate the stale output byte rate of mapping %s after its model changed: %v", mp.ID, err)
		}
	}
	if r.speechRate(ctx, server, app, mp, identity) {
		r.speechRateBackoff.start(mp.ID, now, now.Add(speechRateRetryBackoff))
	}
}

// storedSpeechRate reads what ensureSpeechRate compares: whether the mapping has a usable
// cached output byte rate, and the identity recorded beside it ("" when none is).
func (r *appHealthRunner) storedSpeechRate(ctx context.Context, mappingID string) (haveRate bool, recordedIdentity string, err error) {
	rateRows, err := r.store.ModelMappingCache(ctx, mappingID, routing.ModelMappingCacheOutputByteRate)
	if err != nil {
		return false, "", fmt.Errorf("read the output byte rate cache: %w", err)
	}
	for _, row := range rateRows {
		if _, ok := routing.ParseOutputByteRate(row.Payload); ok && row.ScopeKey == "" {
			haveRate = true
		}
	}
	if !haveRate {
		return false, "", nil
	}
	identityRows, err := r.store.ModelMappingCache(ctx, mappingID, routing.ModelMappingCacheOutputByteRateModel)
	if err != nil {
		return false, "", fmt.Errorf("read the output byte rate identity cache: %w", err)
	}
	for _, row := range identityRows {
		if row.ScopeKey == "" {
			recordedIdentity = row.Payload
		}
	}
	return haveRate, recordedIdentity, nil
}

// upsertSpeechRateCache writes one scope-"" row of the speech rate's two cache types.
func (r *appHealthRunner) upsertSpeechRateCache(ctx context.Context, mappingID, cacheType, payload string) error {
	return r.store.UpsertModelMappingCache(ctx, routing.ModelMappingCacheRow{
		MappingID: mappingID, CacheType: cacheType, ScopeKey: "", Payload: payload, UpdatedAt: r.now(),
	})
}

// cacheSdcppImageOptions reads the image options of one external
// stable_diffusion_cpp application's capability document and records them in
// r.imageOptionsRegistry. Best-effort by design: no registry, a prober that
// cannot read options, or a failed probe each contribute nothing (a failure is
// logged at debug level and keeps whatever an earlier tick cached, which beats
// no options for a transient outage; deleting the application is what evicts
// them, see Retain in runOnce). It is called with the verdict probe's own
// target and credential-carrying context.
func (r *appHealthRunner) cacheSdcppImageOptions(ctx context.Context, app routing.Application, target routing.Target, prober provider.SdcppCapabilitiesProber) {
	if r.imageOptionsRegistry == nil {
		return
	}
	optProber, ok := prober.(provider.SdcppImageOptionsProber)
	if !ok {
		return
	}
	opts, err := optProber.ProbeSdcppImageOptions(ctx, target)
	if err != nil {
		slog.Debug("app health: sdcpp image options probe failed", "app_id", app.ID, "error", err)
		return
	}
	r.imageOptionsRegistry.Set(app.ID, opts)
}

// systemOneCapabilityRows projects one System One probe verdict onto the
// store's row shape: a single routing.CapabilityDecision row attributed to
// routing.CapabilitySourceSystemOneProbe and stamped at, for a yes or a no,
// and no row at all for no verdict, as in sdcppCapabilityRows. Pure: no I/O.
//
// A "no" is a real verdict here: the probe states one only for a 404 (no
// route) or a 501 (a model the server cannot read), which is what entitles
// this source -- and only it, (decision, no) being reserved from manual
// edits -- to establish decision: no.
func systemOneCapabilityRows(verdict string, at time.Time) []routing.CapabilityRow {
	return decisionCapabilityRows(routing.CapabilityDecision, routing.CapabilitySourceSystemOneProbe, verdict, at)
}

// decisionsCapabilityRows is systemOneCapabilityRows for the OpenAI Decisions
// probe: one routing.CapabilityDecisionOpenAI row attributed to
// routing.CapabilitySourceDecisionsProbe.
func decisionsCapabilityRows(verdict string, at time.Time) []routing.CapabilityRow {
	return decisionCapabilityRows(routing.CapabilityDecisionOpenAI, routing.CapabilitySourceDecisionsProbe, verdict, at)
}

func decisionCapabilityRows(capability, source, verdict string, at time.Time) []routing.CapabilityRow {
	if verdict != routing.CapabilityYes && verdict != routing.CapabilityNo {
		return nil
	}
	return []routing.CapabilityRow{{Capability: capability, Verdict: verdict, Source: source, CheckedAt: at}}
}

// systemOneProbeKey is the settled-memory and back-off key of one System One
// probe: the mapping and the identity of what serves it, so a changed identity
// is a new key and is probed again.
func systemOneProbeKey(mappingID, identity string) string {
	return "systemone:" + mappingID + ":" + identity
}

// decisionsProbeKey is systemOneProbeKey for the OpenAI Decisions probe, a key
// of its own so the two probes keep separate settled and back-off state.
func decisionsProbeKey(mappingID, identity string) string {
	return "decisions:" + mappingID + ":" + identity
}

// startSystemOnePasses is the System One decision step of probeServer: for
// every active application that declares decisions and whose last observed
// reachability (reachable, this cycle's probe or the one it reused) is true,
// it starts probeSystemOne DETACHED from the cycle, at most one pass per
// application at a time (systemOneInFlight). A decision probe is a real
// inference with its own timeout (systemOneProbeTimeout), asked of the
// application's mappings one after another, so a blackholed host or a stuck
// model would otherwise hold every server's health derivation and the next
// cycle for that long per unsettled mapping. An application whose pass is
// still in flight is skipped without stamping its cadence, so the first due
// tick after the pass ends starts the next one.
//
// An application that does not declare decisions has no mapping the rule
// could admit (routing.MappingHasAPIFlavor asks the application first), so it
// costs no goroutine and no store read. Its own "systemone:"+id cadence key,
// seen-marked for every such app, paced by the application's effective
// interval; a settled verdict is not asked again within this process while it
// stays on file (systemOneSettled, systemOneDue). An off-mesh server under
// netbird_only is never dialed: its applications are unreachable here. It
// returns the finest cadence it saw, narrowed from nextSeconds.
func (r *appHealthRunner) startSystemOnePasses(ctx context.Context, server routing.AIServer, active []routing.Application, reachable []bool, cfg cycleCfg, state *cycleState, nextSeconds int) int {
	soProber, ok := r.prober.(provider.SystemOneProber)
	if !ok {
		return nextSeconds
	}
	dProber, _ := r.prober.(provider.DecisionsProber)
	probers := decisionProbers{systemOne: soProber, openAI: dProber}
	for i, app := range active {
		if !slices.Contains(app.APIFlavors, routing.APIFlavorDecisions) {
			continue
		}
		key := "systemone:" + app.ID
		state.seen[key] = true
		eff := routing.EffectiveHealthCheckIntervalSeconds(app, cfg.systemSeconds, portal.MinHealthCheckIntervalSeconds, portal.MaxHealthCheckIntervalSeconds)
		nextSeconds = min(nextSeconds, eff)
		if last, ok := state.lastProbed[key]; ok && cfg.tNow.Sub(last) < time.Duration(eff)*time.Second {
			continue
		}
		if !reachable[i] || !r.systemOneInFlight.tryAdd(app.ID) {
			continue
		}
		state.lastProbed[key] = cfg.tNow
		r.systemOnePasses.Add(1)
		go func(app routing.Application) {
			defer r.systemOnePasses.Done()
			defer r.systemOneInFlight.remove(app.ID)
			r.probeSystemOne(ctx, server, app, probers)
		}(app)
	}
	return nextSeconds
}

// systemOneAppView is what probeSystemOne reads once per application before
// it looks at the mappings: for a server_agent application its runtime specs
// by mapping id and the app model names its agent reports loaded.
type systemOneAppView struct {
	agent  bool
	specs  map[string]routing.RuntimeSpec
	loaded map[string]struct{}
}

// systemOneView reads app's systemOneAppView. ok is false when the runtime
// specs of a server_agent application cannot be read: their effective
// flavors cannot be told, so none of its mappings is asked this pass.
func (r *appHealthRunner) systemOneView(ctx context.Context, server routing.AIServer, app routing.Application) (systemOneAppView, bool) {
	view := systemOneAppView{agent: app.Type == routing.ProviderServerAgent, specs: map[string]routing.RuntimeSpec{}, loaded: map[string]struct{}{}}
	if !view.agent {
		return view, true
	}
	specs, err := r.store.RuntimeSpecsByApplication(ctx, app.ID)
	if err != nil {
		log.Printf("app health: runtime specs for app %s failed: %v (no decision probe this tick)", app.ID, err)
		return view, false
	}
	for _, sp := range specs {
		view.specs[sp.MappingID] = sp
	}
	if r.loaded != nil {
		for _, name := range r.loaded.LoadedAppModels(app.ID, server.ID) {
			view.loaded[name] = struct{}{}
		}
	}
	return view, true
}

// systemOneCandidate is one mapping the decision pass may probe: its keys
// (systemOneProbeKey, decisionsProbeKey), the credential to send, whether
// what serves it may be asked at all (false only for a server_agent mapping
// its agent does not report loaded) and whether it is also in scope for the
// OpenAI Decisions probe (openAI).
type systemOneCandidate struct {
	mp                    routing.ModelMapping
	key, decisionsKey     string
	authToken, authHeader string
	loaded, openAI        bool
}

// openAIDecisionsInScope reports whether a candidate mapping is asked the
// OpenAI Decisions question as well (ADR-098): an external vllm application,
// or a server_agent mapping whose runtime spec type is vllm or custom. Every
// other type never gets the request.
func openAIDecisionsInScope(app routing.Application, spec routing.RuntimeSpec, hasSpec, agent bool) bool {
	if !agent {
		return app.Type == routing.ProviderVLLM
	}
	if !hasSpec {
		return false
	}
	switch routing.EffectiveRuntimeSpecType(spec) {
	case routing.RuntimeSpecTypeVLLM, routing.RuntimeSpecTypeCustom:
		return true
	}
	return false
}

// systemOneCandidateFor reports whether mp is one the pass asks about -- an
// active mapping with an app model name whose EFFECTIVE flavors include
// decisions (routing.MappingHasAPIFlavor over routing.EffectiveFields, so a
// server_agent spec's flavors win) and whose effective decision modes are not
// each emulate or disabled (decisionEndpointsEmulatedOrOff) -- and builds its
// systemOneCandidate: the app model name and the application's credential for
// an external application, the launch spec's identity (agentSpecIdentity) and credential
// (routing.SpecUpstreamAuth) for an agent-launched one.
func systemOneCandidateFor(app routing.Application, mp routing.ModelMapping, view systemOneAppView) (systemOneCandidate, bool) {
	if mp.Status != routing.ServerStatusActive || mp.AppModelName == "" {
		return systemOneCandidate{}, false
	}
	spec, hasSpec := view.specs[mp.ID]
	eff := routing.EffectiveFields(app, spec, hasSpec)
	if !routing.MappingHasAPIFlavor(app, eff, routing.APIFlavorDecisions) || decisionEndpointsEmulatedOrOff(eff) {
		return systemOneCandidate{}, false
	}
	c := systemOneCandidate{mp: mp, authToken: app.APIToken, authHeader: app.APITokenHeader, loaded: true}
	identity := mp.AppModelName
	if view.agent {
		identity = agentSpecIdentity(spec)
		c.authToken, c.authHeader = routing.SpecUpstreamAuth(spec, app)
		_, c.loaded = view.loaded[mp.AppModelName]
	}
	c.key = systemOneProbeKey(mp.ID, identity)
	c.decisionsKey = decisionsProbeKey(mp.ID, identity)
	c.openAI = openAIDecisionsInScope(app, spec, hasSpec, view.agent)
	return c, true
}

// decisionEndpointsEmulatedOrOff reports whether neither decision endpoint of
// a mapping needs a verdict (#380): its effective decisions_mode and
// systemone_mode are each emulate (answered by emulation on its chat model,
// without a verdict) or disabled. Such a mapping is not probed; one native
// endpoint is enough for the pass to ask as before, and a mode changed back
// to a native one is asked on the next pass.
func decisionEndpointsEmulatedOrOff(eff routing.EffectiveSpecFields) bool {
	off := func(m routing.EndpointMode) bool {
		return m == routing.EndpointModeEmulate || m == routing.EndpointModeDisabled
	}
	return off(eff.DecisionsMode) && off(eff.SystemOneMode)
}

// decisionProbers are the probes a pass may send: System One always, the
// OpenAI Decisions one only when the provider chain implements it (openAI nil
// otherwise).
type decisionProbers struct {
	systemOne provider.SystemOneProber
	openAI    provider.DecisionsProber
}

// decisionProbe is one probe of one candidate: the state it keeps under its
// own key, the row it writes, and the call. Both probes share the settling
// logic in settleDecisionProbe.
type decisionProbe struct {
	key        string
	capability string
	settled    *mappingSet
	backoff    *mappingBackoff
	refusals   *escalatingBackoff
	refused    error
	rows       func(verdict string, at time.Time) []routing.CapabilityRow
	ask        func(ctx context.Context, target routing.Target, model string) (string, error)
}

// decisionProbesFor lists the probes to send for candidate c: System One
// first, then the OpenAI one when c is in scope and a prober exists.
func (r *appHealthRunner) decisionProbesFor(c systemOneCandidate, probers decisionProbers) []decisionProbe {
	var out []decisionProbe
	if probers.systemOne != nil {
		out = append(out, decisionProbe{
			key: c.key, capability: routing.CapabilityDecision,
			settled: &r.systemOneSettled, backoff: &r.systemOneBackoff, refusals: &r.systemOneRefusals,
			refused: provider.ErrSystemOneProbeRefused, rows: systemOneCapabilityRows, ask: probers.systemOne.ProbeSystemOne,
		})
	}
	if c.openAI && probers.openAI != nil {
		out = append(out, decisionProbe{
			key: c.decisionsKey, capability: routing.CapabilityDecisionOpenAI,
			settled: &r.decisionsSettled, backoff: &r.decisionsBackoff, refusals: &r.decisionsRefusals,
			refused: provider.ErrDecisionsProbeRefused, rows: decisionsCapabilityRows, ask: probers.openAI.ProbeOpenAIDecisions,
		})
	}
	return out
}

// probeSystemOne is the decision pass for ONE application, run detached from
// the health cycle (startSystemOnePasses): for each mapping the pass asks
// about (systemOneCandidateFor) it sends one tiny POST /v1/systemone naming
// the mapping's app model name (provider.SystemOneProber) and, for a mapping
// in scope (openAIDecisionsInScope), one tiny POST /v1/decisions
// (provider.DecisionsProber, ADR-098), and writes the verdicts the answers
// state (systemOneCapabilityRows, decisionsCapabilityRows through
// writeCapabilityRows, so the precedence and change-detection guards hold: an
// operator's yes is never overwritten). The probes are unmetered: they go
// straight through the prober, not the gateway relay, so they leave no usage
// row and no capture.
//
//   - An external application (any type but server_agent) is asked at its
//     ApplicationEndpoint with its own credential, once per (mapping, app model
//     name). Nothing tells the pass whether such a model is loaded, so an
//     upstream that loads models on demand can load each one once for it.
//   - A server_agent mapping is asked through the agent router at the same
//     endpoint, with its runtime spec's credential, once per (mapping,
//     agentSpecIdentity), and only while the agent reports its model loaded
//     (LoadedAppModels): the router starts a child for any request naming it
//     and refreshes its idle timer on every one, so the pass does not ask a
//     model the agent reports unloaded, and does not ask a loaded one again
//     once settled. The loaded set is a snapshot, so a model that unloads
//     within its staleness can still be started once by the probe.
//
// The probe target carries systemOneProbeTimeout, not the loop's probeTimeout:
// the answer is a real inference. One instant (r.now at the start of the
// pass) stamps the back-off windows the pass opens and the CheckedAt of the
// rows it writes. Best-effort: every failure is logged and the pass carries
// on.
func (r *appHealthRunner) probeSystemOne(ctx context.Context, server routing.AIServer, app routing.Application, probers decisionProbers) {
	view, ok := r.systemOneView(ctx, server, app)
	if !ok {
		return
	}
	mappings, err := r.store.MappingsByApplication(ctx, app.ID)
	if err != nil {
		log.Printf("app health: mappings for app %s failed: %v", app.ID, err)
		return
	}
	target := routing.Target{
		Provider: app.Type,
		Endpoint: routing.ApplicationEndpoint(server, app),
		Timeout:  systemOneProbeTimeout,
	}
	now := r.now()
	for _, mp := range mappings {
		if c, ok := systemOneCandidateFor(app, mp, view); ok {
			r.probeSystemOneMapping(ctx, app, probers, target, c, now)
		}
	}
}

// decisionProbeOpenSecret unseals a decision probe's credential. A variable
// so a test can count the unseals; production code never reassigns it.
var decisionProbeOpenSecret = capture.OpenSecret

// probeSystemOneMapping is probeSystemOne for one candidate mapping. A model
// its agent does not report loaded is not asked and has its back-off cleared,
// so a reload is asked at once; a probe that is not due (decisionProbeDue) is
// not sent either, and with none due the credential is not even unsealed.
// Otherwise each due probe's answer is settled by settleDecisionProbe.
func (r *appHealthRunner) probeSystemOneMapping(ctx context.Context, app routing.Application, probers decisionProbers, target routing.Target, c systemOneCandidate, now time.Time) {
	probes := r.decisionProbesFor(c, probers)
	if !c.loaded {
		for _, p := range probes {
			p.backoff.clear(p.key)
		}
		return
	}
	due := make([]decisionProbe, 0, len(probes))
	for _, p := range probes {
		if r.decisionProbeDue(ctx, c, p, now) {
			due = append(due, p)
		}
	}
	if len(due) == 0 {
		return
	}
	// Attach the credential to the probe (fail-open).
	token, _ := decisionProbeOpenSecret(r.cipher, c.authToken)
	probeCtx := provider.WithUpstreamAuth(ctx, c.authHeader, token)
	for _, p := range due {
		verdict, err := p.ask(probeCtx, target, c.mp.AppModelName)
		r.settleDecisionProbe(ctx, app, c, p, verdict, err, now)
	}
}

// decisionProbeDue reports whether probe p of candidate c is to be sent at
// now. A key that settled in this process is not -- as long as the mapping
// still has a row of p's capability on file. An operator who clears the
// verdict in the portal deletes that row, and the probe is the one writer that
// can restore it, so a settled key without a row is forgotten and probed
// again. A capability read that fails keeps the key settled for this pass. A
// key inside its back-off window is not due either.
func (r *appHealthRunner) decisionProbeDue(ctx context.Context, c systemOneCandidate, p decisionProbe, now time.Time) bool {
	if p.settled.has(p.key) {
		if r.decisionRowOnFile(ctx, c.mp.ID, p.capability) {
			return false
		}
		p.settled.remove(p.key)
	}
	return !p.backoff.active(p.key, now)
}

// decisionRowOnFile reports whether mappingID has a row of capability,
// whatever its verdict and source. A read that fails reports true, so a store
// glitch does not turn into a probe.
func (r *appHealthRunner) decisionRowOnFile(ctx context.Context, mappingID, capability string) bool {
	rows, err := r.store.MappingCapabilities(ctx, mappingID)
	if err != nil {
		slog.Debug("app health: capability read for the decision probe failed", "mapping_id", mappingID, "error", err)
		return true
	}
	_, ok := routing.CapabilityRowsByName(rows)[capability]
	return ok
}

// settleDecisionProbe records what probe p of candidate c answered at now. A
// verdict (yes or no) that landed settles the key for this process (so a
// gateway restart re-probes once) and ends any refusal streak. No verdict
// writes nothing and opens a back-off: one decisionProbeRetryBackoff long for an
// answer that can pass on its own (a timeout, a 408, a 429, a 5xx), and, for
// one that will not (p.refused: a 400, 405 or 422), a window that doubles with
// each refusal of the same identity in a row up to decisionProbeRefusedBackoffCap,
// so a model that refuses the probe is not kept loaded by it. A verdict the
// store failed to take opens a decisionProbeRetryBackoff window too.
func (r *appHealthRunner) settleDecisionProbe(ctx context.Context, app routing.Application, c systemOneCandidate, p decisionProbe, verdict string, err error, now time.Time) {
	rows := p.rows(verdict, now)
	if len(rows) == 0 {
		window := decisionProbeRetryBackoff
		if errors.Is(err, p.refused) {
			window = p.refusals.next(c.mp.ID, p.key, decisionProbeRetryBackoff, decisionProbeRefusedBackoffCap)
		}
		p.backoff.start(p.key, now, now.Add(window))
		logDecisionProbeNoVerdict(app, c.mp, p.capability, err)
		return
	}
	if !r.writeCapabilityRows(ctx, c.mp, rows) {
		p.backoff.start(p.key, now, now.Add(decisionProbeRetryBackoff))
		return
	}
	p.backoff.clear(p.key)
	p.refusals.reset(c.mp.ID)
	p.settled.add(p.key)
}

// logDecisionProbeNoVerdict logs a decision probe that stated no verdict: a
// rejected credential at the default level, since only the operator can fix
// it, anything else at debug.
func logDecisionProbeNoVerdict(app routing.Application, mp routing.ModelMapping, capability string, err error) {
	if errors.Is(err, provider.ErrAuthRejected) {
		log.Printf("app health: %s probe for app %s model %q rejected by the upstream (401/403): check the API token", capability, app.ID, mp.AppModelName)
		return
	}
	slog.Debug("app health: decision probe stated no verdict", "capability", capability, "app_id", app.ID, "mapping_id", mp.ID, "model", mp.AppModelName, "error", err)
}

// probeServer runs one probe+derive+sample pass for a SINGLE server: probe
// each active application whose per-application cadence is due (reusing the last
// observed reachability otherwise), run the loaded-model + context-size probe
// passes, derive+persist the server health, and append an availability sample when
// changed / heartbeat-due. It mutates state.lastProbed/lastAvail/seen/liveApps in
// place and returns the finest cadence it saw (narrowed from nextSeconds) plus
// ok=false only when the application list could not be read (the fleet caller
// then skips Retain). The caller supplies the once-per-cycle cfg so every server
// in a fleet pass sees a consistent snapshot.
func (r *appHealthRunner) probeServer(ctx context.Context, server routing.AIServer, cfg cycleCfg, state *cycleState, nextSeconds int) (int, bool) {
	apps, err := r.store.ApplicationsByServer(ctx, server.ID)
	if err != nil {
		log.Printf("app health: list applications for %s failed: %v", server.ID, err)
		return nextSeconds, false
	}
	for _, app := range apps {
		state.liveApps[app.ID] = struct{}{}
	}
	active := make([]routing.Application, 0, len(apps))
	for _, app := range apps {
		if app.Status == routing.ServerStatusActive {
			active = append(active, app)
		}
	}

	// netbird_only outbound restriction: when the toggle is ON, a server that
	// is NOT a NetBird peer is off-mesh and must never be dialed. offMesh is
	// enforced per application below (before the always_reachable short-circuit)
	// and also suppresses this server's loaded-model + context probes so no pass
	// dials it. NetBird-enabled servers are unaffected (their reachability still
	// comes from the real probe over the tunnel); with the toggle OFF this is a
	// no-op (byte-identical to prior behaviour).
	offMesh := cfg.netbirdOnly && !server.NetbirdEnabled

	reachable := make([]bool, len(active))
	var wg sync.WaitGroup
	sem := make(chan struct{}, appHealthProbeConcurrency)
	// unstampSdcpp collects the sd capability keys whose verdict reached no
	// mapping, written by the probe goroutines under unstampMu.
	var unstampMu sync.Mutex
	var unstampSdcpp []string
	for i := range active {
		app := active[i]
		state.seen[app.ID] = true
		if offMesh {
			// netbird_only ON: this off-mesh server is never dialed. Force the
			// application unreachable HERE — before the always_reachable
			// short-circuit and instead of any probe — so both routing (the
			// resolver) and the offered-models set drop it via the shared
			// reachability registry.
			r.registry.Set(app.ID, false, cfg.tNow, netbirdOnlyOffMeshError)
			state.lastProbed[app.ID] = cfg.tNow
			reachable[i] = false
			continue
		}
		mode := routing.EffectiveHealthCheckMode(app)
		if mode == routing.HealthCheckModeAlwaysReachable {
			// Always reachable: no probe, no cadence — set it every cycle.
			r.registry.Set(app.ID, true, cfg.tNow, "")
			state.lastProbed[app.ID] = cfg.tNow
			reachable[i] = true
			continue
		}
		eff := routing.EffectiveHealthCheckIntervalSeconds(app, cfg.systemSeconds, portal.MinHealthCheckIntervalSeconds, portal.MaxHealthCheckIntervalSeconds)
		if eff < nextSeconds {
			nextSeconds = eff
		}
		if last, ok := state.lastProbed[app.ID]; ok && cfg.tNow.Sub(last) < time.Duration(eff)*time.Second {
			// Not due yet: keep the last observed reachability so server health
			// still reflects this application.
			reachable[i] = r.registry.Reachable(app.ID)
			continue
		}
		state.lastProbed[app.ID] = cfg.tNow
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, app routing.Application, mode string) {
			defer wg.Done()
			defer func() { <-sem }()
			var ok bool
			var errMsg string
			// model_sync checks reachability via the model-discovery endpoint
			// and reconciles the application's mappings as a side effect on
			// success; health_path (and any legacy default) does an HTTP probe.
			if mode == routing.HealthCheckModeModelSync {
				ok, errMsg = syncApplication(ctx, r.syncer, server, app, r.probeTimeout)
			} else {
				// Attach the app's per-app upstream credential to the probe (fail-open).
				token, _ := capture.OpenSecret(r.cipher, app.APIToken)
				pctx := provider.WithUpstreamAuth(ctx, app.APITokenHeader, token)
				ok, errMsg = probeApplication(pctx, r.prober, server, app, r.probeTimeout)
			}
			r.registry.Set(app.ID, ok, cfg.tNow, errMsg)
			reachable[idx] = ok
		}(i, app, mode)
	}

	// Loaded-model probe pass: for every active application that declares a
	// status path, GET it on the application's own cadence and record the
	// result in the loaded-model registry (the gateway-poll source). This is
	// independent of the health-check mode — even an always_reachable app can
	// expose a loaded-models endpoint — so it runs as its own pass rather than
	// inside the health branch above. It shares wg+sem with the health probes.
	// A distinct "loaded:"+id cadence key keeps it from colliding with the
	// health cadence; seen[key] is marked for EVERY such app (due or not) so
	// the cleanup below does not drop a not-yet-due app's last-probe time.
	// Skipped entirely for an off-mesh server under netbird_only so this pass
	// never dials it.
	//
	// It reads the stored app.LoadedModelsPath, never
	// routing.EffectiveLoadedModelsProbe, because it writes the loaded-model
	// registry (SetGatewayProbe). For a server_agent application the agent's
	// own report is the truth there, and LoadedAppModels ignores an empty
	// agent report, so a gateway-poll entry would keep a model "loaded" for
	// as long as the agent reports nothing loaded. A server_agent application
	// saved in the portal has the field empty and is skipped here.
	if r.loaded != nil && !offMesh {
		lister, hasLister := r.prober.(provider.LoadedModelLister)
		infoLister, hasInfoLister := r.prober.(provider.LoadedModelInfoLister)
		for i := range active {
			app := active[i]
			if !hasLister || strings.TrimSpace(app.LoadedModelsPath) == "" {
				continue
			}
			key := "loaded:" + app.ID
			state.seen[key] = true
			eff := routing.EffectiveHealthCheckIntervalSeconds(app, cfg.systemSeconds, portal.MinHealthCheckIntervalSeconds, portal.MaxHealthCheckIntervalSeconds)
			if eff < nextSeconds {
				nextSeconds = eff
			}
			if last, ok := state.lastProbed[key]; ok && cfg.tNow.Sub(last) < time.Duration(eff)*time.Second {
				continue
			}
			state.lastProbed[key] = cfg.tNow
			wg.Add(1)
			sem <- struct{}{}
			go func(app routing.Application) {
				defer wg.Done()
				defer func() { <-sem }()
				target := routing.Target{
					Provider: app.Type,
					Endpoint: routing.ApplicationEndpoint(server, app),
					Timeout:  r.probeTimeout,
				}
				// Attach the app's per-app upstream credential to the probe (fail-open).
				token, _ := capture.OpenSecret(r.cipher, app.APIToken)
				pctx := provider.WithUpstreamAuth(ctx, app.APITokenHeader, token)
				// The detail-aware listing when the prober has one: the same GET,
				// plus each model's context window and vision verdict where the
				// document carries them (recorded for strata only, see
				// recordListedModelInfos).
				list := func() ([]provider.ModelInfo, error) {
					if hasInfoLister {
						return infoLister.LoadedModelInfos(pctx, target, app.LoadedModelsPath, app.LoadedModelsFormat)
					}
					names, err := lister.LoadedModels(pctx, target, app.LoadedModelsPath, app.LoadedModelsFormat)
					infos := make([]provider.ModelInfo, 0, len(names))
					for _, name := range names {
						infos = append(infos, provider.ModelInfo{Name: name})
					}
					return infos, err
				}
				infos, err := list()
				if err != nil {
					// Retry once after a short gap before clearing, mirroring
					// probeApplication's anti-flap behaviour, so a single transient
					// blip does not drop the loaded set for a whole cycle.
					select {
					case <-ctx.Done():
						return
					case <-time.After(appHealthRetryGap):
					}
					infos, err = list()
				}
				if err != nil {
					// A persistently failing probe clears the app's gateway-poll set
					// so a stale "loaded" badge does not linger after the endpoint dies.
					r.loaded.SetGatewayProbe(app.ID, nil)
					return
				}
				var models []string
				for _, info := range infos {
					models = append(models, info.Name)
				}
				r.loaded.SetGatewayProbe(app.ID, models)
				r.recordListedModelInfos(ctx, app, infos)
			}(app)
		}
	}

	// Context-size probe pass: for every active application with a context
	// probe path (routing.EffectiveContextProbePath: its own ContextProbePath,
	// or the agent router's per-model /props passthrough for a server_agent
	// application), GET it on the application's own cadence (llama.cpp
	// /props), match each reported model to a mapping by AppModelName, and
	// persist its context_size (metrics_source "probe"). Like the loaded pass
	// this is independent of the health-check mode and runs on its own "ctx:"+id
	// cadence key (seen-marked for EVERY such app so cleanup keeps its last-probe
	// time), sharing wg+sem so wg.Wait() below awaits it too. It is purely a
	// STORE write — no routing/selection change (a later phase consumes it) — and
	// the store's metrics_locked guard makes a manual pin win atomically.
	// Skipped entirely for an off-mesh server under netbird_only so this pass
	// never dials it.
	//
	// Riding the SAME probe response (#51, #49-2/3): each ModelInfo also
	// carries a LiveProgressSupport verdict (see
	// provider.detectLiveProgressSupport) and a Caps verdict set (see
	// provider.detectCapabilities) -- all "" / empty when the body isn't a
	// llama.cpp /props document at all (a vLLM /v1/models body, an Ollama
	// /api/show body, ...). Unlike context_size these are CAPABILITIES, not
	// metrics, so their write (applyCapabilityWrite -> one set of
	// model_mapping_capabilities rows, live-progress among them) carries no
	// metrics_locked guard and is independent of the context-size outcome --
	// and independent of the reported model NAME too, where a nameless /props
	// body leaves nothing to match on (a capability belongs to the server
	// build, a context size to a model); an unknown verdict never becomes a
	// row at all, an unchanged one issues no write, and a verdict a human or
	// the vision benchmark established is never overwritten.
	if r.prober != nil && !offMesh {
		ctxProber, hasCtxProber := r.prober.(provider.ModelInfoProber)
		for i := range active {
			app := active[i]
			// A server_agent application with an empty ContextProbePath probes
			// the router's GET-only /props passthrough per loaded mapping, but
			// only when its agent declared the route: an agent without it
			// would 404 every probe. An operator-set ContextProbePath always
			// wins. The per-mapping loop below further skips a mapping whose
			// spec type serves no /props (routing.EffectiveMappingContextProbePath).
			upstreamProps := hasAgentFeature(r.agents, server.ID, gateway.RuntimeUpstreamPropsFeature)
			probePath := routing.EffectiveContextProbePath(app, upstreamProps)
			if !hasCtxProber || probePath == "" {
				continue
			}
			key := "ctx:" + app.ID
			state.seen[key] = true
			eff := routing.EffectiveHealthCheckIntervalSeconds(app, cfg.systemSeconds, portal.MinHealthCheckIntervalSeconds, portal.MaxHealthCheckIntervalSeconds)
			if eff < nextSeconds {
				nextSeconds = eff
			}
			if last, ok := state.lastProbed[key]; ok && cfg.tNow.Sub(last) < time.Duration(eff)*time.Second {
				continue
			}
			state.lastProbed[key] = cfg.tNow
			wg.Add(1)
			sem <- struct{}{}
			go func(app routing.Application, probePath string) {
				defer wg.Done()
				defer func() { <-sem }()
				target := routing.Target{
					Provider: app.Type,
					Endpoint: routing.ApplicationEndpoint(server, app),
					Timeout:  r.probeTimeout,
				}
				// Attach the app's per-app upstream credential to the probe (fail-open).
				token, _ := capture.OpenSecret(r.cipher, app.APIToken)
				pctx := provider.WithUpstreamAuth(ctx, app.APITokenHeader, token)

				// For a server_agent application the credential is per MAPPING
				// (issue #58): each mapping's spec can carry its own upstream
				// token, and the router forwards whatever header we attach
				// verbatim to the child. Loaded once per app; a read error
				// degrades to the empty map -- every lookup then yields the
				// zero-value spec, whose SpecUpstreamAuth answer is the
				// documented app-token fallback, i.e. exactly the pre-#58
				// behavior of this pass.
				specByMapping := map[string]routing.RuntimeSpec{}
				if app.Type == routing.ProviderServerAgent {
					specs, serr := r.store.RuntimeSpecsByApplication(ctx, app.ID)
					if serr != nil {
						log.Printf("app health: runtime specs for app %s failed: %v (probing with the app token)", app.ID, serr)
					}
					for _, sp := range specs {
						specByMapping[sp.MappingID] = sp
					}
				}

				if strings.Contains(probePath, "{model}") {
					// Per-model endpoint: substitute {model} with each genuinely-loaded
					// model's upstream name and attribute the returned context size
					// DIRECTLY to that mapping — sidestepping the reported-name match the
					// single-probe path relies on. Gated on the loaded-model registry so a
					// not-currently-loaded model is never probed nor attributed.
					loadedSet := map[string]struct{}{}
					for _, name := range r.loaded.LoadedAppModels(app.ID, server.ID) {
						loadedSet[name] = struct{}{}
					}
					if len(loadedSet) == 0 {
						return // nothing known-loaded -> can't guarantee loadedness -> probe nothing
					}
					mappings, err := r.store.MappingsByApplication(ctx, app.ID)
					if err != nil {
						return
					}
					for _, mp := range mappings {
						// Deliberately NOT also skipping mp.MetricsLocked here (#51 follow-up):
						// a locked mapping's CAPABILITIES still need probing -- the row writer
						// below carries no lock guard, because a capability is a property of
						// the upstream build, not a number an operator answers for (see
						// routing.MappingStore.UpsertMappingCapabilities). Skipping the probe
						// here would silently keep those capabilities undetectable forever for
						// any locked mapping on this llama-swap-shaped {model} path. The cost: a
						// locked mapping is now probed (one GET per cadence tick per loaded
						// model) where it previously was not; the context-size write below is
						// unaffected because UpdateMappingContextProbe's own SQL/store guard
						// (`and metrics_locked = 0`) refuses a locked row regardless of whether
						// the probe runs.
						if mp.Status != routing.ServerStatusActive || mp.AppModelName == "" {
							continue
						}
						if _, ok := loadedSet[mp.AppModelName]; !ok {
							continue // only probe genuinely-loaded models
						}
						// The router default reaches the child's /props whatever
						// the child is; a spec type that serves none (sglang_omni,
						// sglang, vllm_sr, audio_cpp, ...) would answer 404 twice
						// per tick (probe + retry) and yield nothing, so it is not
						// asked. A spec read error left specByMapping empty: the
						// zero spec detects as custom, which still probes.
						if routing.EffectiveMappingContextProbePath(app, specByMapping[mp.ID], upstreamProps) == "" {
							continue
						}
						// Per-mapping credential (issue #58): SpecUpstreamAuth
						// resolves mode off/set/random/app against this mapping's
						// spec (zero-value spec => app token, the resolver's exact
						// fallback); the token is SEALED, so OpenSecret it exactly
						// like the app token above (fail-open).
						mctx := pctx
						if app.Type == routing.ProviderServerAgent {
							specToken, header := routing.SpecUpstreamAuth(specByMapping[mp.ID], app)
							specTok, _ := capture.OpenSecret(r.cipher, specToken)
							mctx = provider.WithUpstreamAuth(ctx, header, specTok)
						}
						expanded := provider.ExpandModelPath(probePath, mp.AppModelName)
						infos, perr := ctxProber.ProbeModelInfo(mctx, target, expanded)
						if perr != nil {
							select {
							case <-ctx.Done():
								return
							case <-time.After(appHealthRetryGap):
							}
							infos, perr = ctxProber.ProbeModelInfo(mctx, target, expanded)
						}
						if perr != nil {
							if errors.Is(perr, provider.ErrAuthRejected) {
								// On this path a 401/403 is a MISCONFIGURED token,
								// not "cannot determine": the gateway holds the
								// credential, and an unauthenticated child ignores
								// extra tokens. Repeats each failing cycle by
								// design -- it is the operator signal, and it
								// stops when the token is fixed (issue #58).
								log.Printf("app health: model info probe for app %s model %q rejected by the upstream (401/403): check the runtime spec's API token", app.ID, mp.AppModelName)
							}
							continue
						}
						ctxSize := provider.PickModelContextSize(infos, mp.AppModelName)
						if ctxSize > 0 && ctxSize <= maxProbedContextSize && ctxSize != mp.ContextSize {
							_ = r.store.UpdateMappingContextProbe(ctx, mp.ID, ctxSize, r.now())
						}
						// Additive capability write (#49-3 / #51), independent of
						// the context-size outcome above and read off the SAME
						// probe response -- no extra request. Every verdict that
						// response carried, live-progress included, goes to
						// applyCapabilityWrite as ONE set of rows: they came off
						// one document in one GET, and the row model gives
						// live-progress no reason to keep a writer of its own.
						//
						// Independent of the model NAME as well: both Pick*
						// helpers fall back to the first non-empty verdict when
						// no reported name matches, and this path attributed the
						// probe DIRECTLY (it GETted this mapping's own expanded
						// path), so a /props body carrying capability evidence
						// but no model/model_path still yields this mapping's
						// verdicts. Deliberately not gated on mp.MetricsLocked --
						// see writeCapabilityRows' doc; an unknown verdict
						// becomes no row, an unchanged one no write, and a human's
						// or the benchmark's verdict is never overwritten.
						r.applyCapabilityWrite(ctx, mp, routing.EffectiveMappingKind(app, specByMapping[mp.ID]),
							provider.PickModelCapabilities(infos, mp.AppModelName),
							provider.PickModelLiveProgressSupport(infos, mp.AppModelName),
							r.now())
					}
					return
				}

				infos, err := ctxProber.ProbeModelInfo(pctx, target, probePath)
				if err != nil {
					// Retry once after a short gap before giving up, mirroring the
					// health + loaded probes' anti-flap behaviour.
					select {
					case <-ctx.Done():
						return
					case <-time.After(appHealthRetryGap):
					}
					infos, err = ctxProber.ProbeModelInfo(pctx, target, probePath)
				}
				if err != nil || len(infos) == 0 {
					// A failed/empty probe leaves the stored context_size as-is (unlike
					// the loaded pass, an absent context size must not be "cleared").
					return
				}
				mappings, err := r.store.MappingsByApplication(ctx, app.ID)
				if err != nil {
					return
				}
				for _, info := range infos {
					// Ignore unknown (0) or absurd values; the store guards metrics_locked.
					if info.ContextSize > 0 && info.ContextSize <= maxProbedContextSize {
						for _, mp := range mappings {
							// Skip a locked mapping client-side too (avoids a wasted DB
							// round-trip every cadence for a locked-divergent row); the
							// store's atomic metrics_locked = 0 guard stays the source of
							// truth. Skip an unchanged value so provenance does not churn.
							if mp.AppModelName == info.Name && !mp.MetricsLocked && mp.ContextSize != info.ContextSize {
								_ = r.store.UpdateMappingContextProbe(ctx, mp.ID, info.ContextSize, r.now())
							}
						}
					}
					// Additive capability write (#49-3 / #51), independent of the
					// context-size outcome above and read off the SAME probe
					// response -- no extra request. ONE pass over the mappings
					// for everything this info carried, capability verdicts and
					// live-progress verdict alike: they came off one document, so
					// the row writer takes them together (applyCapabilityWrite)
					// and an info carrying only one of the two still reaches it.
					// An unknown verdict becomes no row (which is what keeps a
					// vLLM /v1/models response, with no
					// default_generation_settings.params at all, from ever being
					// read as "unsupported"), an unchanged one issues no write on
					// this ~30s cadence, and a verdict a human or the vision
					// benchmark established is never overwritten. Deliberately
					// not gated on mp.MetricsLocked -- see writeCapabilityRows.
					//
					// The name-matching rule, for both: a NAMELESS info reaches
					// every mapping of this one-endpoint application, while a
					// NAMED info keeps the strict name equality context
					// attribution always had. parseModelInfo reports a nameless
					// entry when a /props body carries the evidence but no
					// model/model_path -- a capability needs no name, being a
					// property of the server build rather than of a model -- and
					// a single-probe application has exactly ONE endpoint, so
					// every mapping it owns is served by that same build and an
					// unattributable verdict is genuinely theirs. The widening
					// applies only to the case whose alternative is dropping a
					// real verdict on the floor.
					for _, mp := range mappings {
						if info.Name != "" && mp.AppModelName != info.Name {
							continue
						}
						r.applyCapabilityWrite(ctx, mp, routing.EffectiveMappingKind(app, specByMapping[mp.ID]), info.Caps, info.LiveProgressSupport, r.now())
					}
				}
			}(app, probePath)
		}

		// stable-diffusion.cpp capability pass: for every active
		// stable_diffusion_cpp application, read the sd-server's own
		// /sdcpp/v1/capabilities document and derive the image verdict from
		// it (probeSdcppCapabilities). A separate branch from the context
		// probe above because it depends on neither of that branch's gates:
		// ContextProbePath is empty for this type, and the document is not a
		// ModelInfo. It shares that branch's cadence (the application's
		// effective interval) and wg+sem, under its own "sdcpp:"+id key,
		// seen-marked for every such app so the cleanup keeps its last-probe
		// time.
		//
		// It reaches an EXTERNAL sd-server only. An agent-launched sd-server
		// is a server_agent mapping behind the agent's router, which passes
		// only /props through per model, so this pass cannot read its
		// document. That child's verdict comes from the agent instead: the
		// agent reads the same document from the child it launched and
		// reports the image verdict under sdcpp_capabilities, which the
		// agent ingest accepts for image only (internal/gateway's rowSource
		// and runtimeSampleCapabilityRows). The agent sends that source only
		// while this gateway declares capability_source_sdcpp
		// (gatewayAgentFeatures), as the agent last read it, up to about 30s
		// old; the ingest's acceptance does not depend on it.
		//
		// A verdict that reached no active mapping clears its stamp again
		// once the pass is over (unstampSdcpp, after wg.Wait), so the next
		// cycle retries it -- see probeSdcppCapabilities.
		if sdProber, ok := r.prober.(provider.SdcppCapabilitiesProber); ok {
			for i := range active {
				app := active[i]
				if app.Type != routing.ProviderStableDiffusionCpp {
					continue
				}
				key := "sdcpp:" + app.ID
				state.seen[key] = true
				eff := routing.EffectiveHealthCheckIntervalSeconds(app, cfg.systemSeconds, portal.MinHealthCheckIntervalSeconds, portal.MaxHealthCheckIntervalSeconds)
				if eff < nextSeconds {
					nextSeconds = eff
				}
				if last, ok := state.lastProbed[key]; ok && cfg.tNow.Sub(last) < time.Duration(eff)*time.Second {
					continue
				}
				state.lastProbed[key] = cfg.tNow
				wg.Add(1)
				sem <- struct{}{}
				go func(app routing.Application, key string) {
					defer wg.Done()
					defer func() { <-sem }()
					if r.probeSdcppCapabilities(ctx, server, app, sdProber) {
						unstampMu.Lock()
						unstampSdcpp = append(unstampSdcpp, key)
						unstampMu.Unlock()
					}
				}(app, key)
			}
		}

		// audio.cpp capability pass: for every active audio_cpp application,
		// read the server's own /v1/models listing for each of its active
		// mappings and write the speech, transcription, transcription_streaming,
		// speech_clone and speech_streaming verdicts that listing states for that model, and, for a
		// model it states loaded and speech, cache its voices (probeAudioCppModels). A separate
		// branch from the context probe for the same reason as the sdcpp one:
		// audio_cpp has no context probe path, and the listing is not a
		// ModelInfo. It shares that branch's cadence (the application's
		// effective interval) and wg+sem, under its own "audiocpp:"+id key,
		// seen-marked for every such app so the cleanup keeps its last-probe
		// time.
		//
		// Gated on the application's TYPE alone, like the sdcpp pass: the type
		// is a static, operator-run audio.cpp server, which has no runtime
		// spec, so the pass neither needs nor reads one. It reaches such a
		// server only. An agent-managed audio.cpp is a server_agent mapping
		// behind the agent's router, whose /v1/models carries no task, so this
		// pass could state no verdict for it and deliberately leaves it alone:
		// the agent reports that child's verdicts itself, from the child's own
		// listing, under the same audiocpp_models source.
		//
		// No unstamp-on-miss, unlike the sdcpp pass: it asks about mappings
		// that already exist, so no verdict can arrive before its mapping.
		if acProber, ok := r.prober.(provider.AudioCppModelsProber); ok {
			for i := range active {
				app := active[i]
				if app.Type != routing.ProviderAudioCpp {
					continue
				}
				key := "audiocpp:" + app.ID
				state.seen[key] = true
				eff := routing.EffectiveHealthCheckIntervalSeconds(app, cfg.systemSeconds, portal.MinHealthCheckIntervalSeconds, portal.MaxHealthCheckIntervalSeconds)
				if eff < nextSeconds {
					nextSeconds = eff
				}
				if last, ok := state.lastProbed[key]; ok && cfg.tNow.Sub(last) < time.Duration(eff)*time.Second {
					continue
				}
				state.lastProbed[key] = cfg.tNow
				wg.Add(1)
				sem <- struct{}{}
				go func(app routing.Application) {
					defer wg.Done()
					defer func() { <-sem }()
					r.probeAudioCppModels(ctx, server, app, acProber)
				}(app)
			}
		}

		// Agent-launched audio.cpp voices pass (#251): for every active
		// server_agent application, cache the voices of each RUNNING
		// speech audio.cpp child through the agent router's
		// GET /upstream/<model>/v1/audio/voices (probeAgentVoices). It is
		// the twin of the static audio.cpp pass above for the children
		// that pass cannot reach, and like it depends on neither of the
		// context probe's gates, so it is its own branch under its own
		// "agentvoices:"+id cadence key (seen-marked for every such app so
		// the cleanup keeps its last-probe time), sharing the application's
		// effective interval and wg+sem.
		//
		// FAIL-CLOSED on the agent's runtime_voices declaration
		// (gateway.RuntimeVoicesFeature): an older router never serves the
		// route and answers a 404 (runtime.upstream_endpoint_not_allowed
		// from 0.7.0 on, runtime.model_not_managed before 0.7.0), so
		// without positive evidence of the route a probe could not succeed
		// and would only add silent no-op traffic. The
		// route itself is Status-only and never starts a cold child, and
		// the pass additionally asks only models the agent reports
		// loaded (probeAgentVoices).
		if voicesLister, ok := r.prober.(provider.AudioCppVoicesLister); ok && r.loaded != nil &&
			hasAgentFeature(r.agents, server.ID, gateway.RuntimeVoicesFeature) {
			for i := range active {
				app := active[i]
				if app.Type != routing.ProviderServerAgent {
					continue
				}
				key := "agentvoices:" + app.ID
				state.seen[key] = true
				eff := routing.EffectiveHealthCheckIntervalSeconds(app, cfg.systemSeconds, portal.MinHealthCheckIntervalSeconds, portal.MaxHealthCheckIntervalSeconds)
				if eff < nextSeconds {
					nextSeconds = eff
				}
				if last, ok := state.lastProbed[key]; ok && cfg.tNow.Sub(last) < time.Duration(eff)*time.Second {
					continue
				}
				state.lastProbed[key] = cfg.tNow
				wg.Add(1)
				sem <- struct{}{}
				go func(app routing.Application) {
					defer wg.Done()
					defer func() { <-sem }()
					r.probeAgentVoices(ctx, server, app, voicesLister)
				}(app)
			}
		}
	}
	wg.Wait()
	// Only now, with every probe goroutine done, is state.lastProbed safe to
	// write from here again.
	for _, key := range unstampSdcpp {
		delete(state.lastProbed, key)
	}
	// The one-time automatic audio benchmark (#340) runs after the probes, so it
	// asks only about applications this cycle found reachable, with the
	// capability verdicts the audio.cpp pass just wrote.
	r.startAudioBenchmarks(ctx, server, active, reachable)
	// The System One decision pass starts after the probes too, detached from
	// this cycle, for the applications this cycle found reachable.
	nextSeconds = r.startSystemOnePasses(ctx, server, active, reachable, cfg, state, nextSeconds)

	reachableCount := 0
	for _, ok := range reachable {
		if ok {
			reachableCount++
		}
	}
	health := deriveServerHealth(len(active), reachableCount)
	if err := r.store.SetServerHealth(ctx, server.ID, health); err != nil {
		log.Printf("app health: set health for %s failed: %v", server.ID, err)
	}

	// Event-sourced availability sampling: append a sample whenever the derived
	// (health, agent-reporting) state changes or the heartbeat is due, so the
	// availability history captures every transition without churning a row per
	// cycle. Best-effort — a write error is logged and never disrupts the loop or
	// SetServerHealth; lastAvail is updated ONLY on a successful insert so a
	// failed write is retried next cycle. agentPresence is nil-safe (-> false).
	// The window is the EFFECTIVE per-server agent-presence timeout — the
	// server's own AgentPresenceTimeoutSeconds override when set, else the
	// system-wide default read this cycle — mirroring the same computation
	// serverDTO uses for the "Agent" status column, so the availability
	// timeline and that column always agree.
	agentWindow := time.Duration(routing.EffectiveAgentPresenceTimeoutSeconds(server, cfg.agentPresenceDefault, portal.MinAgentPresenceTimeoutSeconds, portal.MaxAgentPresenceTimeoutSeconds)) * time.Second
	agentReporting := reportingWithin(r.agents, server.ID, agentWindow)
	netbirdConnected := server.NetbirdConnected
	prev, seenAvail := state.lastAvail[server.ID]
	changed := !seenAvail || prev.health != health ||
		prev.agentReporting != agentReporting || prev.netbirdConnected != netbirdConnected
	heartbeatDue := seenAvail && cfg.tNow.Sub(prev.at) >= availabilityHeartbeat
	if changed || heartbeatDue {
		sample := routing.ServerAvailabilitySample{
			ServerID:         server.ID,
			ReportedAt:       cfg.tNow,
			Health:           health,
			ReachableCount:   reachableCount,
			ActiveCount:      len(active),
			AgentReporting:   agentReporting,
			NetbirdConnected: netbirdConnected,
		}
		if err := r.store.InsertServerAvailabilitySample(ctx, sample); err != nil {
			log.Printf("app health: insert availability sample for %s failed: %v", server.ID, err)
		} else {
			state.lastAvail[server.ID] = availWriteState{health: health, agentReporting: agentReporting, netbirdConnected: netbirdConnected, at: cfg.tNow}
		}
	}
	return nextSeconds, true
}

// runForServer runs a single scoped health pass for one server, out of
// band from the fleet cadence — the immediate reaction to a ServerAgent
// reactivation. It reads the once-per-cycle cfg, loads the one server, and runs
// probeServer against the SHARED state.lastProbed/lastAvail maps (so the fleet loop
// then treats these apps as freshly probed). It does NOT run Retain or prune
// lastProbed (fleet-only concerns), and does not touch the ticker cadence. It MUST
// be called from the app-health loop goroutine so the shared maps stay race-free.
func (r *appHealthRunner) runForServer(ctx context.Context, serverID string, state *cycleState) {
	server, err := r.store.AIServerByID(ctx, serverID)
	if err != nil {
		log.Printf("app health (server %s): lookup failed: %v", serverID, err)
		return
	}
	cfg := r.cycleConfig(ctx)
	state.seen = make(map[string]bool)         // throwaway: no lastProbed cleanup in a scoped pass
	state.liveApps = make(map[string]struct{}) // throwaway: no Retain in a scoped pass
	_, _ = r.probeServer(ctx, server, cfg, state, cfg.systemSeconds)
}

// clampWakeInterval floors the loop's wake cadence at the minimum allowed probe
// interval (and guards a non-positive value) so a stray value can't spin the loop.
func clampWakeInterval(seconds int) time.Duration {
	if seconds < portal.MinHealthCheckIntervalSeconds {
		seconds = portal.MinHealthCheckIntervalSeconds
	}
	return time.Duration(seconds) * time.Second
}

// recordListedModelInfos persists what a strata application's loaded-models
// listing (provider.LoadedModelInfoLister over its /v1/models) reported for
// each model onto the mappings matched by AppModelName:
//
//   - the context window (context_length, else meta.n_ctx), with the
//     context-probe pass's rules: provenance "probe", a locked mapping is left
//     alone (the store guard enforces it too), an unchanged or absurd value is
//     not written;
//   - a vision yes (architecture.input_modalities lists "image") as a
//     capability row of source strata_models, through writeCapabilityRows and
//     so with its precedence and change-detection guards. Only a yes is ever
//     reported; no modality list is no verdict.
//
// It records for routing.ProviderStrata only: the parse is generic, but every
// other type's application behaves exactly as before, so a vllm-typed
// application pointed at an upstream that happens to emit context_length
// (another gateway instance does) keeps its operator-set size. And only for an
// application without its own ContextProbePath, which is then the source for
// both, so two sources never alternate on one mapping. This is what gives a
// Strata LAN share, whose only readable route is /v1/models, a context size
// and its image input.
func (r *appHealthRunner) recordListedModelInfos(ctx context.Context, app routing.Application, infos []provider.ModelInfo) {
	if app.Type != routing.ProviderStrata || strings.TrimSpace(app.ContextProbePath) != "" {
		return
	}
	byName := listedInfosByName(infos)
	if len(byName) == 0 {
		return
	}
	mappings, err := r.store.MappingsByApplication(ctx, app.ID)
	if err != nil {
		log.Printf("app health: mappings for app %s failed: %v (listed model info not recorded)", app.ID, err)
		return
	}
	now := r.now()
	for _, mp := range mappings {
		info, ok := byName[mp.AppModelName]
		if !ok || mp.Status != routing.ServerStatusActive {
			continue
		}
		r.recordListedModelInfo(ctx, mp, info, now)
	}
}

// listedInfosByName indexes the listed infos that carry a usable context size
// or a vision yes, dropping absurd context sizes.
func listedInfosByName(infos []provider.ModelInfo) map[string]provider.ModelInfo {
	byName := map[string]provider.ModelInfo{}
	for _, info := range infos {
		if info.ContextSize > maxProbedContextSize {
			info.ContextSize = 0
		}
		if info.ContextSize > 0 || info.Caps.Vision == routing.CapabilityYes {
			byName[info.Name] = info
		}
	}
	return byName
}

// recordListedModelInfo writes one mapping's listed context size and vision yes.
func (r *appHealthRunner) recordListedModelInfo(ctx context.Context, mp routing.ModelMapping, info provider.ModelInfo, now time.Time) {
	if size := info.ContextSize; size > 0 && !mp.MetricsLocked && mp.ContextSize != size {
		_ = r.store.UpdateMappingContextProbe(ctx, mp.ID, size, now)
	}
	if info.Caps.Vision == routing.CapabilityYes {
		r.writeCapabilityRows(ctx, mp, []routing.CapabilityRow{{
			Capability: routing.CapabilityVision, Verdict: routing.CapabilityYes,
			Source: routing.CapabilitySourceStrataModels, CheckedAt: now,
		}})
	}
}

// probeApplication probes one application, retrying once after appHealthRetryGap
// on failure. It returns reachability and the last error message (empty when
// reachable).
func probeApplication(ctx context.Context, prober provider.Prober, server routing.AIServer, app routing.Application, probeTimeout time.Duration) (bool, string) {
	target := routing.Target{
		Provider: app.Type,
		Endpoint: routing.ApplicationEndpoint(server, app),
		Timeout:  probeTimeout,
	}
	if err := prober.Probe(ctx, target, app.HealthCheckPath); err == nil {
		return true, ""
	}
	select {
	case <-time.After(appHealthRetryGap):
	case <-ctx.Done():
		return false, ctx.Err().Error()
	}
	if err := prober.Probe(ctx, target, app.HealthCheckPath); err != nil {
		return false, err.Error()
	}
	return true, ""
}

// syncApplication reconciles one application's model mappings via the system
// model syncer (model_sync mode) and reports REACHABILITY of the upstream. It
// retries once after appHealthRetryGap when the upstream listing fails.
//
// Reachability tracks the upstream model-discovery call only: the syncer returns
// portal.ErrApplicationSyncFailed exactly when ListModels fails (or is
// unavailable), so that — and only that — marks the application unreachable. Any
// OTHER error is a local reconcile/persistence problem AFTER the upstream
// answered; it is logged but must NOT take a healthy upstream out of routing
// (this is why health_path mode, which never touches the store, cannot be
// knocked offline by a local DB hiccup either).
func syncApplication(ctx context.Context, syncer modelSyncer, server routing.AIServer, app routing.Application, probeTimeout time.Duration) (bool, string) {
	if syncer == nil {
		return false, "model syncer unavailable"
	}
	if reachable, errMsg := attemptModelSync(ctx, syncer, server, app, probeTimeout); reachable {
		return true, errMsg
	}
	select {
	case <-time.After(appHealthRetryGap):
	case <-ctx.Done():
		return false, ctx.Err().Error()
	}
	return attemptModelSync(ctx, syncer, server, app, probeTimeout)
}

// attemptModelSync runs one reconcile and classifies the outcome into
// reachability. The reconcile's ListModels uses http.DefaultClient (no client
// timeout) with a zero Target.Timeout, so each attempt is bounded with
// probeTimeout via the context to keep a hung upstream from stalling the probe
// cycle.
func attemptModelSync(ctx context.Context, syncer modelSyncer, server routing.AIServer, app routing.Application, probeTimeout time.Duration) (bool, string) {
	attemptCtx := ctx
	if probeTimeout > 0 {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithTimeout(ctx, probeTimeout)
		defer cancel()
	}
	_, err := syncer.SyncApplicationModelsForApp(attemptCtx, server, app)
	switch {
	case err == nil:
		return true, ""
	case errors.Is(err, portal.ErrApplicationSyncFailed):
		// Upstream model listing failed -> unreachable.
		return false, err.Error()
	default:
		// The upstream answered (listing succeeded); a local reconcile/store
		// error must not take the application offline. Log and stay reachable.
		log.Printf("app health: model_sync reconcile for %s hit a local error (upstream reachable): %v", app.ID, err)
		return true, ""
	}
}

// deriveServerHealth maps active/reachable application counts to a server health
// state: all reachable -> healthy; some -> degraded; none (including zero active
// applications) -> unhealthy.
func deriveServerHealth(activeCount, reachableCount int) string {
	switch {
	case activeCount == 0:
		return routing.HealthUnhealthy
	case reachableCount == activeCount:
		return routing.HealthHealthy
	case reachableCount == 0:
		return routing.HealthUnhealthy
	default:
		return routing.HealthDegraded
	}
}

// startAudioBenchmarks is the health loop's step for the gateway's one-time automatic audio
// benchmark (#340): for every reachable audio.cpp or server_agent application of the server,
// it asks r.audioBenchmark about each audio mapping that still lacks what the run measures,
// until one run is started -- a run holds the server, so asking further this cycle would only
// be refused. It asks only where the gateway could start a run, by the gateway's own rules and
// with the cheapest read first:
//   - the mapping alone (audioBenchmarkCandidate): active, unlocked, and lacking what the run
//     measures at least if its spec is replicable (gateway.AudioAutoRunWanted);
//   - its effective flavors (gateway.AudioTargetFlavors, from the application and the launch
//     spec, the specs read once per application and cycle): it serves audio only and is
//     routed audio. A chat model with an audio verdict keeps its text benchmark and is never
//     asked about, and its capability rows are never read;
//   - the rule with its spec (gateway.AudioAutoRunWanted): a mapping with metrics but no ramp
//     result is wanted only on a replicable spec;
//   - its stored capability rows: a speech or transcription verdict, the ones the static
//     audio.cpp pass writes and the agent reports.
//
// The gateway's answer decides whether the mapping is asked about again. A started run and a
// settled refusal (gateway.AudioAutoRunSettled: the run was started already, or the mapping is
// a clone model without a preset voice, say) are remembered in r.audioBenchmarkSettled, per
// mapping and replicable value of its spec (audioBenchmarkSettledKey), and the mapping is not
// asked about again until the process restarts, this loop writes a changed voices list for
// it, or its spec is made replicable or not. A deferred mapping (another run, live traffic, the agent's
// features not known yet) is asked about again on the next cycle. Everything else is the
// gateway's decision: the clone model's preset, the once-per-process rule and the idle gate.
// With no trigger wired the step does nothing at all.
func (r *appHealthRunner) startAudioBenchmarks(ctx context.Context, server routing.AIServer, active []routing.Application, reachable []bool) {
	if r.audioBenchmark == nil {
		return
	}
	for i, app := range active {
		if !reachable[i] || (app.Type != routing.ProviderAudioCpp && app.Type != routing.ProviderServerAgent) {
			continue
		}
		if r.startAudioBenchmarksForApp(ctx, server, app) {
			return
		}
	}
}

// startAudioBenchmarksForApp is startAudioBenchmarks for one reachable audio application: it
// asks about each of the application's mappings in turn and reports whether a run was
// started, which ends the step for this cycle.
func (r *appHealthRunner) startAudioBenchmarksForApp(ctx context.Context, server routing.AIServer, app routing.Application) bool {
	mappings, err := r.store.MappingsByApplication(ctx, app.ID)
	if err != nil {
		slog.Debug("app health: mappings for the automatic audio benchmark failed", "app_id", app.ID, "error", err)
		return false
	}
	specs := r.audioBenchmarkSpecs(app)
	for _, mp := range mappings {
		settledKey, ask := r.audioBenchmarkAsk(ctx, app, mp, specs)
		if !ask {
			continue
		}
		switch r.audioBenchmark(ctx, server, app, mp) {
		case gateway.AudioAutoRunStarted:
			r.audioBenchmarkSettled.add(settledKey)
			return true
		case gateway.AudioAutoRunSettled:
			r.audioBenchmarkSettled.add(settledKey)
		}
	}
	return false
}

// audioBenchmarkAsk reports whether the gateway is to be asked about mp this cycle, by the
// rules startAudioBenchmarks lists, cheapest read first, and answers the mapping's
// audioBenchmarkSettledKey for remembering the gateway's answer.
func (r *appHealthRunner) audioBenchmarkAsk(ctx context.Context, app routing.Application, mp routing.ModelMapping, specs audioBenchmarkSpecReader) (string, bool) {
	if !audioBenchmarkCandidate(mp) {
		return "", false
	}
	spec, hasSpec, err := specs(ctx, mp.ID)
	if err != nil {
		return "", false
	}
	settledKey := audioBenchmarkSettledKey(mp.ID, spec.Replicable)
	if r.audioBenchmarkSettled.has(settledKey) {
		return "", false
	}
	if !gateway.AudioTargetFlavors(app, spec, hasSpec) || !gateway.AudioAutoRunWanted(mp, spec.Replicable) {
		return "", false
	}
	rows, err := r.store.MappingCapabilities(ctx, mp.ID)
	if err != nil {
		slog.Debug("app health: capabilities for the automatic audio benchmark failed", "mapping_id", mp.ID, "error", err)
		return "", false
	}
	byName := routing.CapabilityRowsByName(rows)
	if byName[routing.CapabilitySpeech].Verdict != routing.CapabilityYes && byName[routing.CapabilityTranscription].Verdict != routing.CapabilityYes {
		return "", false
	}
	return settledKey, true
}

// audioBenchmarkSettledKey is a mapping's key in audioBenchmarkSettled: its id and whether its
// launch spec is replicable (false without a spec). A mapping is settled per shape of its
// spec, as the gateway's own once-per-process rule is: an operator who turns replicable on or
// off has the portal clear the ramp result, which counted the other shape, and the mapping is
// asked about again.
func audioBenchmarkSettledKey(mappingID string, replicable bool) string {
	if replicable {
		return mappingID + "\x00replicable"
	}
	return mappingID
}

// audioBenchmarkCandidate reports whether a mapping may still lack what the automatic audio
// benchmark measures, from the mapping alone: it is active and unlocked, and the gateway's
// rule (gateway.AudioAutoRunWanted) holds for it at least if its spec is replicable. A ramp
// result, a measured 0 included, carries its limit, so a mapping with one is never asked
// about again, and its spec is not read for it.
func audioBenchmarkCandidate(mp routing.ModelMapping) bool {
	if mp.Status != routing.ServerStatusActive || mp.MetricsLocked || mp.AppModelName == "" {
		return false
	}
	return gateway.AudioAutoRunWanted(mp, true)
}

// audioBenchmarkSpecReader answers one mapping's launch spec for the automatic audio
// benchmark's rules -- (spec, hasSpec, err), like the gateway's own read -- from its
// application's specs, which are read at most once per cycle and only once a candidate needs
// them. An application that is not server_agent has none: (zero, false, nil). A failed read
// is logged once and answered for every mapping of the application; the mappings are then
// not asked about this cycle.
type audioBenchmarkSpecReader func(ctx context.Context, mappingID string) (routing.RuntimeSpec, bool, error)

// audioBenchmarkSpecs is app's audioBenchmarkSpecReader.
func (r *appHealthRunner) audioBenchmarkSpecs(app routing.Application) audioBenchmarkSpecReader {
	var (
		read      bool
		byMapping map[string]routing.RuntimeSpec
		err       error
	)
	return func(ctx context.Context, mappingID string) (routing.RuntimeSpec, bool, error) {
		if app.Type != routing.ProviderServerAgent {
			return routing.RuntimeSpec{}, false, nil
		}
		if !read {
			read = true
			var specs []routing.RuntimeSpec
			if specs, err = r.store.RuntimeSpecsByApplication(ctx, app.ID); err != nil {
				slog.Debug("app health: launch specs for the automatic audio benchmark failed", "app_id", app.ID, "error", err)
			}
			byMapping = make(map[string]routing.RuntimeSpec, len(specs))
			for _, spec := range specs {
				byMapping[spec.MappingID] = spec
			}
		}
		if err != nil {
			return routing.RuntimeSpec{}, false, err
		}
		spec, ok := byMapping[mappingID]
		return spec, ok, nil
	}
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import strataFixtureText from './shared/__fixtures__/strata-launch-q8_0.json?raw';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  CLUSTER_SPEC_REFRESH_MS,
  CLUSTER_START_NOTICE_MS,
  CLUSTER_START_REFRESH_MS,
  OVERRIDE_WRITE_TIMEOUT_MS,
  RESTART_STOP_TIMEOUT_MS,
  RESTART_VANISH_GRACE_MS,
  RuntimeAdminSection,
} from './RuntimeAdminSection';
import { ToastProvider } from './shared/ToastProvider';
import { errorLabelByCode } from './shared/format';
import { PortalApiError } from '../api/transport';
import type { PortalApi } from './shared/types';
import { messages } from '../i18n';
import type {
  BenchmarkRunDTO,
  BenchmarkStatus,
  CoResidency,
  CreateMappingRequest,
  EndpointMode,
  GPUBudget,
  HardwareGPU,
  HardwareResponse,
  PortalApplication,
  PortalModelMapping,
  PortalServer,
  PutRuntimeSpecRequest,
  RuntimeReport,
  RuntimeReportContent,
  RuntimeSpec,
  ServerBinary,
  RuntimeLogBatch,
  RuntimeLogState,
  RuntimeStatus,
  UpdateMappingRequest,
  UpdateServerRequest,
  VRAMGPUItemDTO,
  VRAMReportDTO,
} from '../api';

// One per-test timeout for this whole file (#175). Its tests drive the portal's
// largest form, where DOM queries are expensive: one getByLabelText on the open
// create form (about 1,000 elements) takes 70-110 ms on a developer machine,
// and a test makes up to dozens of them, so some 40 tests take over 1 s there
// and the slowest about 3.6 s. A shared CI runner under the full suite's
// parallel load runs this file 3-4.5 times slower, which has pushed a test of
// one describe block after another past vitest's 5 s default -- a different one
// each time. A budget raised block by block only moved the failure on, so the
// file sets one for every test, with room for its slowest test on the slowest
// runner seen. A test that hangs still fails, at this bound. vi.setConfig
// applies to this file only.
vi.setConfig({ testTimeout: 30_000 });

const t = messages.de;

const server: PortalServer = {
  id: 'srv_1',
  name: 'S1',
  domain: 's1.example.test',
  server_path_suffix: '',
  netbird_enabled: false,
  netbird_setup_key_id: '',
  netbird_group_id: '',
  netbird_peer_id: '',
  netbird_connected: false,
  netbird_group_ids: [],
  netbird_peer_managed: false,
  netbird_policy_override: '',
  netbird_allow_ping: false,
  netbird_ping_exclude: false,
  status: 'active',
  health_status: 'healthy',
  owners: [],
  last_seen_at: null,
  created_at: '2026-07-16T12:00:00Z',
  agent_status: 'unconfigured',
  agent_presence_timeout_seconds: 0,
  estimated_watts: 0,
  idle_watts: 0,
  price_per_kwh: 0,
  pue: 0,
  price_unit: 'eur_cent',
  admin_groups: [],
  system_group_id: '',
  system_group_name: '',
};

const application: PortalApplication = {
  id: 'app_1',
  server_id: 'srv_1',
  type: 'server_agent',
  port: 8081,
  scheme: 'http',
  endpoint: 'http://s1.example.test:8081',
  // The server_agent type default (applicationTypeDefaults): a parent created
  // through the application form carries both text flavors.
  api_flavors: ['openai', 'anthropic'],
  priority: 0,
  weight: 0,
  timeout_ms: 600000,
  affinity_ttl_seconds: 1800,
  admission_queue_timeout_seconds: 0,
  status: 'active',
  always_reachable: false,
  health_check_path: '/v1/health',
  health_check_mode: 'health_path',
  health_check_interval_seconds: 0,
  responses_mode: 'passthrough',
  messages_mode: 'passthrough',
  responses_live_timings_enabled: false,
  loaded_models_path: '/running',
  loaded_models_format: 'llama_swap',
  context_probe_path: '',
  app_path_suffix: '',
  api_token_set: false,
  api_token_header: '',
  benchmark_schedule_enabled: false,
  benchmark_schedule_interval_seconds: 0,
  opportunistic_metrics_enabled: false,
  proxy_listen_port: 0,
  proxy_excluded: false,
  reachable: true,
  last_checked_at: '2026-07-16T12:00:00Z',
  created_at: '2026-07-16T12:00:00Z',
};

function makeMapping(overrides: Partial<PortalModelMapping> = {}): PortalModelMapping {
  return {
    id: 'map_1',
    application_id: 'app_1',
    gateway_model_name: 'gw-model',
    app_model_name: 'app-model',
    status: 'active',
    created_at: '2026-07-16T12:00:00Z',
    gen_tokens_per_second: 0,
    prompt_tokens_per_second: 0,
    load_time_ms: 0,
    context_size: 0,
    is_mtp: false,
    vision_capable: false,
    capabilities: [],
    energy_wh_per_token: 0,
    metrics_locked: false,
    metrics_source: '',
    metrics_updated_at: null,
    max_concurrency: 0,
    recommended_concurrency: 0,
    gen_tokens_per_second_at_capacity: 0,
    ...overrides,
  };
}

function makeSpec(overrides: Partial<RuntimeSpec> = {}): RuntimeSpec {
  return {
    configured: false,
    mapping_id: 'map_1',
    enabled: false,
    binary: '',
    args: [],
    env: {},
    work_dir: '',
    listen_port: 0,
    health_path: '',
    health_timeout_seconds: 0,
    startup_timeout_seconds: 0,
    idle_timeout_seconds: 0,
    admission_wait_timeout_seconds: 0,
    pinned: false,
    admin_state: '',
    set_visible_devices: false,
    visible_devices_mode: 'env',
    execution_mode: 'native',
    process_tree: 'direct',
    wsl_distro: '',
    gpus: [],
    ram_estimate_mb: 0,
    ram_measured_mb: 0,
    // A spec that never opted into instances, as the backend stores one: off,
    // no bounds, the default parallelism, and nothing measured yet.
    replicable: false,
    min_instances: 0,
    max_instances: 0,
    instance_parallelism: 0,
    startup_measured_ms: 0,
    effective_idle_timeout_seconds: 0,
    instances_min_exceeds_realtime: false,
    api_token_mode: 'app',
    api_token_set: false,
    api_token_header_source: 'app',
    api_token_header: '',
    app_api_token_set: false,
    app_api_token_header: '',
    // What the backend stores for a spec written without flavors, and so what
    // a configured spec carries unless a test says otherwise.
    api_flavors: ['openai', 'anthropic'],
    responses_mode: 'passthrough',
    messages_mode: 'passthrough',
    // The wire always carries both; a configured spec stores the defaults.
    decisions_mode: 'auto',
    systemone_mode: 'auto',
    responses_live_timings_enabled: false,
    type: '',
    metrics_path: '',
    context_probe_path: '',
    effective_type: '',
    resolved_metrics_path: '',
    resolved_context_probe_path: '',
    role: 'other',
    ...overrides,
  };
}

// What GET /runtime-spec answers for a mapping with no spec row
// (GetRuntimeSpec's synthesized document): configured false, no flavors, and
// both modes "" -- never set, so Go's zero value, sent without omitempty. The
// RuntimeSpec type says EndpointMode for the modes; the wire says "" here, so
// the cast is the point. effective_type is 'custom', which the empty binary
// detects as; custom's resolved probe paths are the '' makeSpec already has.
// The app-derived echoes match the module's default parent, which has no API
// token.
function unconfiguredSpec(mappingId: string): RuntimeSpec {
  return makeSpec({
    configured: false,
    mapping_id: mappingId,
    api_flavors: [],
    responses_mode: '' as EndpointMode,
    messages_mode: '' as EndpointMode,
    effective_type: 'custom',
  });
}

// Shared by both the API-token mode tests and the header-source tests below:
// opens the edit sub-view for a single pre-existing spec.
async function openApiTokenSpecEdit(
  specOverrides: Partial<RuntimeSpec> = {},
  applicationOverride?: PortalApplication,
) {
  const rendered = renderSection({
    mappings: [makeMapping({ id: 'map_1' })],
    specsByMappingId: {
      map_1: makeSpec({
        configured: true,
        mapping_id: 'map_1',
        // Binary is a required field; a save in these tests must not be
        // silently blocked by HTML5 constraint validation over a fact this
        // describe block has no interest in.
        binary: '/usr/bin/llama-server',
        ...specOverrides,
      }),
    },
    ...(applicationOverride ? { application: applicationOverride } : {}),
  });
  await screen.findByText('gw-model');
  fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
  await screen.findByLabelText(t.runtimeSpecBinary);
  return rendered;
}

// Minimal-but-valid HardwareResponse for the "server limits" telemetry-prefill
// and drift-warning tests: only the GPU list varies per test, everything else
// is boilerplate HardwareReport shape the type requires.
function makeHardware(gpus: HardwareGPU[], os = 'linux'): HardwareResponse {
  return {
    available: true,
    report: {
      collected_at: '2026-07-16T12:00:00Z',
      agent_version: '1.0.0',
      os,
      arch: 'amd64',
      cpu: { model: '', vendor: '', physical_cores: 0, logical_threads: 0, base_mhz: 0 },
      memory: { total_bytes: 0 },
      mainboard: { vendor: '', product: '', version: '' },
      bios: { vendor: '', version: '' },
      gpus,
    },
  };
}

function makeStatus(overrides: Partial<RuntimeStatus> = {}): RuntimeStatus {
  return {
    spec_id: 'spec_1',
    // Instance 0: the one row every spec has, and the only one of a spec that
    // is not replicable.
    instance: 0,
    model: 'app-model',
    state: 'running',
    since: '2026-07-16T12:00:00Z',
    in_flight: 0,
    restarts: 0,
    context_size: 0,
    active_requests: 0,
    queue_depth: 0,
    metrics_probe: '',
    context_probe: '',
    ...overrides,
  };
}

// The default (gateway-source) runtime report: nothing ever reported, so the
// screen stays writable. agent_version/agent_features are always present on
// this DTO (they come from the latest telemetry row, not the report).
// An idle benchmark status. The model-mapping tab's edit mask polls the
// server's active runs to gate its context-size probe button.
const idleBenchmark: BenchmarkStatus = {
  running: false,
  server_id: 'srv_1',
  scope: 'application',
  total: 0,
  done: 0,
};

function makeReport(overrides: Partial<RuntimeReport> = {}): RuntimeReport {
  return { available: false, agent_version: '', agent_features: [], ...overrides };
}

// A file-mode report: `source: 'file'` on the NESTED report object (the
// RuntimeReport itself has no `source` field), which is the whole read-only
// trigger for this screen.
function fileModeReport(
  config: unknown,
  extra: Partial<RuntimeReportContent> = {},
  reportOverrides: Partial<RuntimeReport> = {},
): RuntimeReport {
  return {
    available: true,
    collected_at: '2026-07-16T12:00:00Z',
    updated_at: '2026-07-16T12:00:00Z',
    agent_version: '0.2.0',
    agent_features: ['runtime_manager'],
    report: { source: 'file', collected_at: '2026-07-16T12:00:00Z', config, ...extra },
    ...reportOverrides,
  };
}

function renderSection(
  opts: {
    mappings?: PortalModelMapping[];
    specsByMappingId?: Record<string, RuntimeSpec>;
    // The owning application, for the few tests that need a field of it other
    // than the module default -- e.g. a non-empty `context_probe_path`, which
    // is what enables the shared mask's context-probe button.
    application?: PortalApplication;
    // The server's applications, as the benchmark sub-view lists them; only
    // `application` owns `mappings`.
    serverApplications?: PortalApplication[];
    // The three calls `MappingForm`'s context probe makes, overridable exactly
    // as MappingSection's own tests override them.
    activeBenchmarks?: PortalApi['activeBenchmarks'];
    benchmarkStatus?: PortalApi['benchmarkStatus'];
    probeMappingContext?: PortalApi['probeMappingContext'];
    probeMappingVram?: PortalApi['probeMappingVram'];
    // The cluster head editor's per-member usage reset.
    resetClusterMemberUsage?: PortalApi['resetClusterMemberUsage'];
    // The launch-spec form reads a mapping's benchmark history to find the
    // newest applicable VRAM measurement for its per-GPU apply affordance.
    mappingBenchmarks?: PortalApi['mappingBenchmarks'];
    warnings?: string[];
    // The stored co-residency document (mode + explicit pairs); defaults to
    // opt_out with no pairs, what a fresh application starts as.
    coresidency?: CoResidency;
    // Never resolves -- simulates the GET still being in flight, for the
    // "must not write before the fetch settles" regression tests.
    coresidencyPending?: boolean;
    gpuBudgets?: GPUBudget[];
    gpuBudgetsPending?: boolean;
    // Task 22b / C1: the two OTHER failure shapes, for the three resources
    // that only ever had "pending". `*Failing` rejects the FIRST call (a hard
    // failure with nothing in hand, `error`); `*FailsOnCall` rejects the
    // given 1-based call so an earlier one can succeed first, which is the
    // failed-RELOAD-over-an-existing-payload state (`stale-error`). Both are
    // the same options the report resource already had.
    mappingsFailing?: boolean;
    // Fix round 1, C4: the mappings resource was the one of the three that
    // gained no `*FailsOnCall`, so its `stale-error` state -- the only one that
    // still renders rows and override actions -- had no test at all.
    mappingsFailsOnCall?: number;
    // Fix round 1, M8: the fourth resource. Same two shapes as the others.
    warningsFailing?: boolean;
    warningsFailsOnCall?: number;
    coresidencyFailing?: boolean;
    coresidencyFailsOnCall?: number;
    // The editor groups by each spec's role, so it waits for every per-mapping
    // spec GET to SETTLE: these two hold one back forever / fail it, to pin that
    // wait and the "failed read lands in the other group" rule.
    specPendingIds?: string[];
    specFailingIds?: string[];
    // The role is DERIVED server-side from state this screen changes (a mapping's
    // capability verdicts, a spec's presence) and from state it does not (a
    // probe's verdicts). The fake backend has no verdict-to-role logic, so these
    // say what the server's derived role BECOMES once that mapping is updated or
    // its spec is deleted; every later spec GET answers it.
    roleAfterMappingUpdate?: Record<string, RuntimeSpec['role']>;
    roleAfterSpecDelete?: Record<string, RuntimeSpec['role']>;
    gpuBudgetsFailing?: boolean;
    gpuBudgetsFailsOnCall?: number;
    hardware?: HardwareResponse;
    // The server's binary inventory (the Binaries tab and the pickers).
    binaries?: ServerBinary[];
    runtimeMaxProcesses?: number;
    // Task 22: the file-mode/feature-negotiation report, and the live SSE.
    report?: RuntimeReport;
    reportPending?: boolean;
    // Fix round 1, I3: `useResource` on error sets `error` and leaves
    // `data === null`, so a FAILED report GET is a THIRD fact, not the same
    // one as a pending GET. The FIRST call rejects and every later one
    // resolves, so a single test can drive both the failure render and the
    // retry that recovers from it.
    reportFailing?: boolean;
    // Fix round 2: the OTHER failure shape -- a GET that fails while `data`
    // still holds an earlier payload (`useResource` never clears it). Reached
    // in place by the LANGUAGE switch (see `rerenderWithLocale`); `server.id`
    // is a loader dep too, but a real server switch remounts, so that is the
    // defensive case. 1-based call index.
    reportFailsOnCall?: number;
    // Pushed synchronously from inside the subscribe call, i.e. exactly like
    // the stream's `snapshot` frame arriving on connect.
    statusRows?: RuntimeStatus[];
    // The live-status Start and Stop. By default a start answers its instance
    // running and a stop answers stopping.
    startRuntime?: PortalApi['startRuntime'];
    stopRuntime?: PortalApi['stopRuntime'];
    // Fields of the server beyond the module default (#434: the legacy GPU
    // vendor and its note).
    server?: Partial<PortalServer>;
    dismissGpuVendorNote?: PortalApi['dismissGpuVendorNote'];
    // Asked to read the server again after a change of it (#434: the GPU
    // vendor note's dismissal).
    onServerRefresh?: () => void;
  } = {},
) {
  const mappings = opts.mappings ?? [];
  const specsByMappingId = opts.specsByMappingId ?? {};
  // What the fake backend stores per mapping id: the spec GET answers it, a
  // spec PUT replaces it, and a spec or mapping DELETE removes it. The
  // override actions read the spec again before each write, so a read after
  // a write has to see that write, as it does against the real backend. One
  // difference is kept: after a mapping DELETE the GET answers the
  // unconfigured document, where the real backend answers 404 for a mapping
  // it no longer has.
  const storedSpecs: Record<string, RuntimeSpec> = { ...specsByMappingId };
  // Role changes the server made behind the stored documents' backs; see the
  // two `roleAfter*` options.
  const liveRoles: Record<string, RuntimeSpec['role']> = {};
  // One value for the initial render AND both rerender helpers: a helper that
  // silently swapped the application back to the module default would make a
  // mid-flow rerender change a fact the test did not mean to change.
  const applicationForTest = opts.application ?? application;
  const created: CreateMappingRequest[] = [];
  const updatedMappings: { id: string; body: UpdateMappingRequest }[] = [];
  const putSpecs: { mappingId: string; body: PutRuntimeSpecRequest }[] = [];
  const deletedSpecIds: string[] = [];
  const deletedMappingIds: string[] = [];
  const putCoresidencyBodies: CoResidency[] = [];
  const putBudgets: GPUBudget[][] = [];
  const updatedServers: { id: string; body: UpdateServerRequest }[] = [];
  const serverForTest: PortalServer = {
    ...server,
    runtime_max_processes: opts.runtimeMaxProcesses,
    ...opts.server,
  };
  // Captured from the subscribe call so a test can drive the live stream
  // frame by frame (both `snapshot` and `update` are full replacements).
  let onDataCb: ((rows: RuntimeStatus[]) => void) | null = null;
  let onStatusCb: ((status: 'open' | 'error') => void) | null = null;
  let unsubscribeCount = 0;
  const logSubscriptions: string[] = [];
  let logUnsubscribeCount = 0;
  let reportCalls = 0;
  let mappingsCalls = 0;
  let coresidencyCalls = 0;
  let gpuBudgetsCalls = 0;
  let warningsCalls = 0;
  const subscribedServerIds: string[] = [];

  const fakeApi = {
    mappings: vi.fn((applicationId: string) => {
      if (applicationId !== applicationForTest.id) return Promise.resolve({ data: [] });
      mappingsCalls += 1;
      if (
        (opts.mappingsFailing && mappingsCalls === 1) ||
        opts.mappingsFailsOnCall === mappingsCalls
      ) {
        return Promise.reject(new Error('mappings unavailable'));
      }
      return Promise.resolve({ data: mappings });
    }),
    createMapping: vi.fn(async (_aid: string, body: CreateMappingRequest) => {
      created.push(body);
      return makeMapping({ id: 'map_created', ...(body as Partial<PortalModelMapping>) });
    }),
    updateMapping: vi.fn(async (id: string, body: UpdateMappingRequest) => {
      updatedMappings.push({ id, body });
      const roleNow = opts.roleAfterMappingUpdate?.[id];
      if (roleNow) liveRoles[id] = roleNow;
      // Models the real PATCH: every field is a pointer, so an ABSENT key
      // leaves the stored value alone. Merging onto makeMapping()'s DEFAULTS
      // instead made an omitted `status` come back as 'active' -- the fake
      // itself performing the silent re-enable this screen exists to prevent,
      // and hiding it from the test that asks about it.
      const current = mappings.find((m) => m.id === id) ?? makeMapping({ id });
      return { ...current, id, ...(body as Partial<PortalModelMapping>) };
    }),
    deleteMapping: vi.fn(async (id: string) => {
      deletedMappingIds.push(id);
      delete storedSpecs[id];
      return { ok: true };
    }),
    runtimeSpec: vi.fn(async (mappingId: string) => {
      if (opts.specPendingIds?.includes(mappingId)) return new Promise<RuntimeSpec>(() => {});
      if (opts.specFailingIds?.includes(mappingId)) throw new Error('spec unavailable');
      const spec = storedSpecs[mappingId] ?? unconfiguredSpec(mappingId);
      const live = liveRoles[mappingId];
      return live ? { ...spec, role: live } : spec;
    }),
    putRuntimeSpec: vi.fn(async (mappingId: string, body: PutRuntimeSpecRequest) => {
      putSpecs.push({ mappingId, body });
      // `id` (the SPEC id, the join key against the live status stream) is
      // preserved exactly as the backend does -- a PUT never re-keys the row.
      // The stored document is normalized the way the backend normalizes it
      // (normalizeFlavors, the mode defaults in putRuntimeSpec): an empty
      // flavor list comes back as both text flavors, an empty mode as
      // passthrough. Echoing the body verbatim hid exactly that widening.
      const stored = makeSpec({
        configured: true,
        mapping_id: mappingId,
        id: specsByMappingId[mappingId]?.id,
        // The derived role is a read-only echo the backend recomputes on every
        // read (the PUT response included); the fake keeps what was stored.
        role: storedSpecs[mappingId]?.role ?? 'other',
        ...body,
        api_flavors: body.api_flavors.length > 0 ? body.api_flavors : ['openai', 'anthropic'],
        responses_mode: body.responses_mode || 'passthrough',
        messages_mode: body.messages_mode || 'passthrough',
      });
      storedSpecs[mappingId] = stored;
      return stored;
    }),
    deleteRuntimeSpec: vi.fn(async (id: string) => {
      deletedSpecIds.push(id);
      delete storedSpecs[id];
      const roleNow = opts.roleAfterSpecDelete?.[id];
      if (roleNow) liveRoles[id] = roleNow;
      return { ok: true };
    }),
    runtimeCoresidency: vi.fn(() => {
      coresidencyCalls += 1;
      if (opts.coresidencyPending) return new Promise<CoResidency>(() => {});
      if (
        (opts.coresidencyFailing && coresidencyCalls === 1) ||
        opts.coresidencyFailsOnCall === coresidencyCalls
      ) {
        return Promise.reject(new Error('coresidency unavailable'));
      }
      // A FRESH document per call, like a real JSON response.
      const stored = opts.coresidency ?? { mode: 'opt_out', pairs: [] };
      return Promise.resolve({ mode: stored.mode, pairs: stored.pairs.map((p) => ({ ...p })) });
    }),
    putRuntimeCoresidency: vi.fn(async (_appId: string, body: CoResidency) => {
      putCoresidencyBodies.push(body);
      return body;
    }),
    runtimeWarnings: vi.fn(() => {
      warningsCalls += 1;
      if (
        (opts.warningsFailing && warningsCalls === 1) ||
        opts.warningsFailsOnCall === warningsCalls
      ) {
        return Promise.reject(new Error('warnings unavailable'));
      }
      return Promise.resolve({ warnings: opts.warnings ?? [] });
    }),
    gpuBudgets: vi.fn(() => {
      gpuBudgetsCalls += 1;
      if (opts.gpuBudgetsPending) return new Promise<{ budgets: GPUBudget[] }>(() => {});
      if (
        (opts.gpuBudgetsFailing && gpuBudgetsCalls === 1) ||
        opts.gpuBudgetsFailsOnCall === gpuBudgetsCalls
      ) {
        return Promise.reject(new Error('budgets unavailable'));
      }
      // A FRESH array per call, like a real JSON response: `setData` with the
      // identical object would make React bail out of the render and the
      // re-seed effect would never re-run, which is not what a re-GET does.
      return Promise.resolve({ budgets: (opts.gpuBudgets ?? []).map((b) => ({ ...b })) });
    }),
    putGpuBudgets: vi.fn(async (_serverId: string, body: { budgets: GPUBudget[] }) => {
      putBudgets.push(body.budgets);
      // The authoritative post-save list is NOT the request body echoed back:
      // expected_uuid/expected_name are a drift detector the BACKEND snapshots
      // from telemetry the first time a budget row is created, so a row saved
      // without them comes back carrying them. Echoing the body verbatim made
      // "kept the draft" and "re-seeded from the server's answer" produce
      // byte-identical DOM -- which is why the M9 re-seed test could not fail
      // when the dirty-flag reset its own comment guards was deleted.
      return {
        budgets: body.budgets.map((b) => ({
          ...b,
          expected_uuid: b.expected_uuid || `GPU-${b.index}-UUID`,
          expected_name: b.expected_name || `card-at-${b.index}`,
        })),
      };
    }),
    runtimeReport: vi.fn(() => {
      reportCalls += 1;
      if (opts.reportPending) return new Promise<RuntimeReport>(() => {});
      if (opts.reportFailing && reportCalls === 1) {
        return Promise.reject(new Error('report unavailable'));
      }
      if (opts.reportFailsOnCall === reportCalls) {
        return Promise.reject(new Error('report unavailable'));
      }
      return Promise.resolve(opts.report ?? makeReport());
    }),
    subscribeRuntimeStatus: vi.fn(
      (
        _serverId: string,
        onData: (rows: RuntimeStatus[]) => void,
        onStatus?: (status: 'open' | 'error') => void,
      ) => {
        onDataCb = onData;
        onStatusCb = onStatus ?? null;
        subscribedServerIds.push(_serverId);
        if (opts.statusRows) onData(opts.statusRows);
        return () => {
          unsubscribeCount++;
        };
      },
    ),
    // T3's per-row log view. Recorded rather than inert: subscribing is what
    // makes the agent stream, so a test that wants to prove a view was (or was
    // not) opened has to be able to see it.
    subscribeRuntimeLogs: vi.fn(
      (
        _serverId: string,
        specId: string,
        _onBatch: (batch: RuntimeLogBatch) => void,
        _onState: (state: RuntimeLogState) => void,
      ) => {
        logSubscriptions.push(specId);
        return () => {
          logUnsubscribeCount++;
        };
      },
    ),
    updateServer: vi.fn(async (id: string, body: UpdateServerRequest) => {
      updatedServers.push({ id, body });
      // Only runtime_max_processes matters to Area 3's own round trip; the
      // other UpdateServerRequest fields are typed looser (e.g. `status` as
      // a bare `string`) than PortalServer's own field types, so they are
      // deliberately not blindly spread onto the returned server here.
      return { ...serverForTest, id, runtime_max_processes: body.runtime_max_processes };
    }),
    serverHardware: vi.fn(async () => opts.hardware ?? ({ available: false } as HardwareResponse)),
    startRuntime: vi.fn(
      opts.startRuntime ?? (async () => ({ instance: 0, state: 'running' as const })),
    ),
    stopRuntime: vi.fn(
      opts.stopRuntime ??
        (async (_mappingId: string, instance: number) => ({
          instance,
          state: 'stopping' as const,
        })),
    ),
    // The model-mapping tab reuses `MappingForm`, whose context-size probe polls
    // the server's running benchmarks to gate its button. `activeBenchmarks`
    // must RESOLVE (to an empty list) rather than be absent: a rejection lands
    // in the poll's own catch and leaves the button in the wrong state.
    activeBenchmarks: opts.activeBenchmarks ?? vi.fn(async () => []),
    benchmarkStatus: opts.benchmarkStatus ?? vi.fn(async () => idleBenchmark),
    probeMappingContext: opts.probeMappingContext ?? vi.fn(async () => idleBenchmark),
    probeMappingVram: opts.probeMappingVram ?? vi.fn(async () => idleBenchmark),
    // The per-row benchmark action opens `BenchmarkSection`, which loads the
    // server's apps + the scoped mapping's history on mount and subscribes to
    // its live SSE. Exactly the six methods it calls beyond the two above.
    applications: vi.fn(async () => ({ data: opts.serverApplications ?? [applicationForTest] })),
    benchmarkServer: vi.fn(async () => idleBenchmark),
    benchmarkApplication: vi.fn(async () => idleBenchmark),
    benchmarkMapping: vi.fn(async () => idleBenchmark),
    mappingBenchmarks: opts.mappingBenchmarks ?? vi.fn(async () => []),
    subscribeBenchmark: vi.fn(() => () => {}),
    // The RPC tab's manual member specs and its consent picker.
    rpcMemberSpecs: vi.fn(async () => ({ data: [] })),
    serverAdminGroupCandidates: vi.fn(async () => []),
    createRPCMemberSpec: vi.fn(async () => ({}) as never),
    updateRPCMemberSpec: vi.fn(async () => ({}) as never),
    deleteRPCMemberSpec: vi.fn(async () => undefined),
    // The Binaries tab and the binary pickers.
    serverBinaries: vi.fn(async () => ({ data: opts.binaries ?? [] })),
    createServerBinary: vi.fn(async () => ({}) as never),
    updateServerBinary: vi.fn(async () => ({}) as never),
    deleteServerBinary: vi.fn(async () => undefined),
    // The cluster head editor's member picker.
    clusterCandidates: vi.fn(async () => ({ data: [] })),
    applicationClusterCandidates: vi.fn(async () => ({ data: [] })),
    resetClusterMemberUsage:
      opts.resetClusterMemberUsage ??
      vi.fn(async (mappingId: string) => storedSpecs[mappingId] as RuntimeSpec),
    dismissGpuVendorNote: opts.dismissGpuVendorNote ?? vi.fn(async () => undefined),
  };

  const view = render(
    <ToastProvider>
      <RuntimeAdminSection
        t={t}
        api={fakeApi}
        server={serverForTest}
        application={applicationForTest}
        // Drives the probe's status poll immediately, like MappingSection's own
        // tests. Without it forwarded, the shared mask's one async loop is
        // testable on the ordinary screen and not on this tab.
        pollIntervalMs={0}
        onServerRefresh={opts.onServerRefresh}
      />
    </ToastProvider>,
  );
  return {
    fakeApi,
    /** What the fake backend stores per mapping id (see its declaration). */
    storedSpecs,
    created,
    updatedMappings,
    putSpecs,
    deletedSpecIds,
    deletedMappingIds,
    putCoresidencyBodies,
    putBudgets,
    updatedServers,
    unmount: view.unmount,
    stream: {
      /** One full-replacement frame (`snapshot` or `update` -- same shape). */
      push: (rows: RuntimeStatus[]) => act(() => onDataCb?.(rows)),
      /**
       * A frame pushed WITHOUT act(), i.e. handed to the component but not
       * yet flushed to the DOM. That is what makes the render-vs-click race
       * reproducible: the button in the document still carries the previous
       * render's `disabled` and its onClick still closes over the previous
       * render's row, exactly as in the browser during the ~1 s between two
       * frames.
       */
      pushUnflushed: (rows: RuntimeStatus[]) => onDataCb?.(rows),
      setStatus: (status: 'open' | 'error') => act(() => onStatusCb?.(status)),
      unsubscribes: () => unsubscribeCount,
      subscribedServerIds,
    },
    // T3: which specs a log view was opened for, and how many were closed
    // again. Closing is what tells the agent to stop streaming, so both halves
    // are observable.
    logs: {
      subscribedSpecIds: logSubscriptions,
      unsubscribes: () => logUnsubscribeCount,
    },
    /**
     * How many times the mapping list was GET. The model-mapping tab and the
     * three tabs beside it read ONE copy of these rows, so a write on the tab
     * must be visible everywhere WITHOUT a refetch -- that is the property
     * this counter pins.
     */
    mappingsCallCount: () => mappingsCalls,
    /**
     * Unmounts ONLY RuntimeAdminSection, leaving the ToastProvider mounted
     * above it. `view.unmount()` tears the provider down too, so a toast
     * pushed after unmount has nowhere to render and the assertion passes
     * for the wrong reason; this one observes the component's own
     * mounted-guard directly.
     */
    detachSection: () => view.rerender(<ToastProvider>{null}</ToastProvider>),
    /** Re-renders with a different server, to exercise a mid-flow switch. */
    rerenderWithServer: (id: string) =>
      view.rerender(
        <ToastProvider>
          <RuntimeAdminSection
            t={t}
            api={fakeApi}
            server={{ ...serverForTest, id }}
            application={applicationForTest}
          />
        </ToastProvider>,
      ),
    /**
     * Re-renders with another locale's translation table, i.e. the language
     * menu being used (App.tsx holds `locale` in state and reads
     * `messages[locale]`, so the tree re-renders rather than remounting).
     *
     * That is the deps change that reaches `stale-error` on this screen while
     * the component STAYS MOUNTED: `t` is a dep of every `useResource` here,
     * so a switch re-runs all of them, and `useResource` leaves the previous
     * payload in `data` if the re-run fails. `server.id` is a dep too, but a
     * real server switch remounts (`ApplicationSection` is rendered with
     * `key={`app-${server.id}`}` in ServerList.tsx), so the language switch is
     * the reachable one.
     */
    rerenderWithLocale: (next: typeof t) =>
      view.rerender(
        <ToastProvider>
          <RuntimeAdminSection
            t={next}
            api={fakeApi}
            server={serverForTest}
            application={applicationForTest}
          />
        </ToastProvider>,
      ),
  };
}

/**
 * Waits for the button called `name` to be present AND ENABLED — the
 * synchronisation point that an accessible name alone is not.
 *
 * Two controls on this screen are gated on a mapping's LAZY per-row spec GET
 * (`useEffect` over `mappings` → `api.runtimeSpec`), and both look ready
 * before it lands:
 *
 *  - The row's single **Delete**. `rowActions` labels it
 *    `meaning === 'mapping' ? t.mappingDelete : t.runtimeSpecDelete`, so the
 *    pre-GET `'unknown'` state carries the SAME name as the settled `'spec'`
 *    state — and is `disabled` (`rowBusy || meaning === 'unknown'`). A query by
 *    name therefore MATCHES the disabled control (Testing Library's role
 *    queries do not filter on `disabled`), and React drops `onClick` on a
 *    disabled `<button>`: the click is swallowed and no confirm dialog opens.
 *  - The live-status row's **write actions** (Start / Stop / Pin /
 *    Clear override / Restart). `statusActions` looks the row up in
 *    `specByRuntimeId`, which is built from `specsById`, and returns only the
 *    log view when there is no entry — so here the control is ABSENT rather
 *    than disabled, and a synchronous query fails with "Unable to find". They
 *    can additionally be disabled by `overridesLocked`.
 *
 * `toBeEnabled()` covers both shapes: `getByRole` inside `waitFor` retries
 * through the absent phase, and the matcher rejects the disabled phase.
 *
 * Returns nothing on purpose, so the caller cannot keep what it waited on:
 * `IconAction` wraps only the disabled variant in a `<span>` (to hang the
 * tooltip on a non-interactive control), so the button's DOM node is REPLACED
 * when the read lands. Every caller re-queries.
 *
 * Not a substitute for `findByRole('dialog')`: an enabled click yields its
 * dialog synchronously inside `fireEvent`'s `act()` (measured), so the
 * synchronous dialog queries in this file are correct as they stand and
 * awaiting them would only trade an instant error for a timeout.
 *
 * Cannot be used inside `vi.useFakeTimers()` — see the C1 test below for why.
 */
async function waitForEnabledButton(name: string): Promise<void> {
  await waitFor(() => expect(screen.getByRole('button', { name })).toBeEnabled());
}

afterEach(cleanup);

describe('RuntimeAdminSection tab strip', () => {
  it('renders the specs/co-residency/limits/status tabs, all four wired to real data', async () => {
    const { stream } = renderSection();
    // "specs" is the active tab, so its Tab label AND its Panel title render
    // at once (both say "Runtime-Spezifikationen") -- scope to the tab role.
    expect(await screen.findByRole('tab', { name: t.runtimeSpecs })).toBeInTheDocument();
    expect(screen.getByText(t.runtimeCoresidency)).toBeInTheDocument();
    expect(screen.getByText(t.runtimeLimits)).toBeInTheDocument();
    // Scoped to the tab role like `runtimeSpecs` above, because the specs
    // table's live-state column now carries this label too and a bare text
    // query would match twice. NOT coverage for that relabel: this reads the
    // TAB's label, which the relabel did not touch, and it passes whichever
    // label the column carries. The relabel is pinned by "labels the two tabs'
    // status columns with two different words" below.
    expect(screen.getByRole('tab', { name: t.runtimeLiveStatus })).toBeInTheDocument();

    // Co-residency: with zero launch specs (default renderSection), the "need
    // two" hint renders instead of the editor -- proves this tab is wired to real
    // data, not the old placeholder.
    fireEvent.click(screen.getByText(t.runtimeCoresidency));
    expect(await screen.findByText(t.coresidencyNeedTwo)).toBeInTheDocument();

    // Limits: the GPU-budget/process-limit form renders (also no longer a
    // placeholder).
    fireEvent.click(screen.getByText(t.runtimeLimits));
    expect(await screen.findByLabelText(t.runtimeMaxProcesses)).toBeInTheDocument();

    // Status: the live table renders its own empty state (the stream is open
    // and reports nothing), no longer the generic area placeholder.
    stream.setStatus('open');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
    expect(await screen.findByText(t.runtimeStatusEmpty)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeAreaPlaceholder)).not.toBeInTheDocument();
  });
});

describe('RuntimeAdminSection launch specs list', () => {
  it('renders the specs list with spec data', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          enabled: true,
          binary: '/usr/local/bin/llama-server',
          pinned: true,
          idle_timeout_seconds: 300,
          gpus: [{ vendor: '', index: 0, vram_estimate_mb: 22000, vram_measured_mb: 0 }],
        }),
      },
    });

    await screen.findByText('gw-model');
    // binary basename, not the full path
    expect(await screen.findByText('llama-server')).toBeInTheDocument();
    expect(screen.getByText('0: 22000 MB')).toBeInTheDocument();
    // The pinned column header AND the pinned-chip cell both carry this text.
    expect(screen.getAllByText(t.runtimeSpecPinned).length).toBeGreaterThanOrEqual(2);
  });

  // The per-GPU cell shows the EFFECTIVE VRAM, the number the admission
  // arithmetic actually charges, not the operator's raw estimate: the larger of
  // the agent's measurement and the operator's estimate, so the estimate is a
  // floor and a higher measurement raises the charge. There is no lock.
  describe('effective VRAM and RAM columns', () => {
    const effectiveSpecs = {
      // measured above the estimate: the measurement is effective.
      map_measured_over: makeSpec({
        configured: true,
        mapping_id: 'map_measured_over',
        gpus: [{ vendor: '', index: 0, vram_estimate_mb: 8000, vram_measured_mb: 9000 }],
      }),
      // measured BELOW the estimate: the estimate stays as a floor (max), the
      // lower measurement does not replace it.
      map_estimate_floor: makeSpec({
        configured: true,
        mapping_id: 'map_estimate_floor',
        gpus: [{ vendor: '', index: 0, vram_estimate_mb: 8000, vram_measured_mb: 5000 }],
      }),
      // never measured (0 = unknown): the estimate.
      map_unmeasured: makeSpec({
        configured: true,
        mapping_id: 'map_unmeasured',
        gpus: [{ vendor: '', index: 0, vram_estimate_mb: 8000, vram_measured_mb: 0 }],
      }),
      // two cards: 9000 (measured over estimate) + 3000 (never measured, so
      // its estimate) = 12000.
      map_pair: makeSpec({
        configured: true,
        mapping_id: 'map_pair',
        gpus: [
          { vendor: '', index: 0, vram_estimate_mb: 8000, vram_measured_mb: 9000 },
          { vendor: '', index: 1, vram_estimate_mb: 3000, vram_measured_mb: 0 },
        ],
      }),
      // no GPU rows at all: nothing to total.
      map_nogpu: makeSpec({ configured: true, mapping_id: 'map_nogpu' }),
      // RAM: measured over estimate, estimate over measured, and neither.
      map_ram_measured: makeSpec({
        configured: true,
        mapping_id: 'map_ram_measured',
        ram_estimate_mb: 4096,
        ram_measured_mb: 6000,
      }),
      map_ram_estimate: makeSpec({
        configured: true,
        mapping_id: 'map_ram_estimate',
        ram_estimate_mb: 4096,
        ram_measured_mb: 2000,
      }),
      map_ram_unknown: makeSpec({
        configured: true,
        mapping_id: 'map_ram_unknown',
        ram_estimate_mb: 0,
        ram_measured_mb: 0,
      }),
    };

    function renderEffective() {
      renderSection({
        mappings: Object.keys(effectiveSpecs).map((id) =>
          makeMapping({ id, gateway_model_name: `gw-${id}` }),
        ),
        specsByMappingId: effectiveSpecs,
      });
    }

    // A row's cells fill in only once THAT row's spec has loaded, so every
    // assertion waits on the cell instead of reading it once.
    async function expectCell(rowKey: string, column: string, text: string) {
      await waitFor(() =>
        expect(cellForColumn(`gw-${rowKey}`, column)).toHaveTextContent(new RegExp(`^${text}$`)),
      );
    }

    it('shows the larger of the measurement and the estimate as the GPU VRAM', async () => {
      renderEffective();
      await expectCell('map_measured_over', t.runtimeSpecGpus, '0: 9000 MB');
      await expectCell('map_estimate_floor', t.runtimeSpecGpus, '0: 8000 MB');
      await expectCell('map_unmeasured', t.runtimeSpecGpus, '0: 8000 MB');
      // The raw estimate of the measured-over row is not what the cell says.
      expect(cellForColumn('gw-map_measured_over', t.runtimeSpecGpus)).not.toHaveTextContent(
        '8000',
      );
    });

    it('totals the effective VRAM of every GPU, with the same max rule', async () => {
      renderEffective();
      await expectCell('map_pair', t.runtimeSpecGpus, '0: 9000 MB, 1: 3000 MB');
      await expectCell('map_pair', t.runtimeSpecVramTotal, '12000 MB');
      await expectCell('map_measured_over', t.runtimeSpecVramTotal, '9000 MB');
      await expectCell('map_estimate_floor', t.runtimeSpecVramTotal, '8000 MB');
    });

    it('renders an em-dash total for a spec with no GPU rows', async () => {
      renderEffective();
      await expectCell('map_nogpu', t.runtimeSpecGpus, '—');
      await expectCell('map_nogpu', t.runtimeSpecVramTotal, '—');
    });

    it('shows the larger of measured and estimated RAM, and an em-dash when both are 0', async () => {
      renderEffective();
      await expectCell('map_ram_measured', t.runtimeSpecRam, '6000 MB');
      await expectCell('map_ram_estimate', t.runtimeSpecRam, '4096 MB');
      await expectCell('map_ram_unknown', t.runtimeSpecRam, '—');
    });
  });

  // The live status frame carries the process's measured RAM
  // (RuntimeStatus.ram_measured_mb). For a spec whose live row carries it, the
  // RAM column prefers it: max(live, durable measured, estimate). Each spec
  // joins its status row through its own `id`, the key the stream carries as
  // spec_id. Its own describe, not more rows in the one above: the list pages
  // at 10 rows.
  describe('live VRAM in the GPU and VRAM columns', () => {
    // The spec list reads each spec once; the agent's measurement is written
    // back afterwards. Like the RAM column, the GPU columns therefore take the
    // live status frame into the max() rule, so a measurement shows without a
    // page reload -- the case a wsl spec hits first, since its VRAM is only
    // known once the start window settles.
    const vramSpecs = {
      map_wsl_live: makeSpec({
        configured: true,
        mapping_id: 'map_wsl_live',
        id: 'spec_wsl_live',
        execution_mode: 'wsl',
        wsl_distro: 'Ubuntu-24.04',
        gpus: [{ vendor: '', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 }],
      }),
      map_native_under: makeSpec({
        configured: true,
        mapping_id: 'map_native_under',
        id: 'spec_native_under',
        gpus: [{ vendor: '', index: 0, vram_estimate_mb: 4000, vram_measured_mb: 5000 }],
      }),
      map_other_index: makeSpec({
        configured: true,
        mapping_id: 'map_other_index',
        id: 'spec_other_index',
        gpus: [{ vendor: '', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 }],
      }),
    };
    const vramFrame = [
      makeStatus({ spec_id: 'spec_wsl_live', gpus: [{ index: 0, vram_measured_mb: 9000 }] }),
      makeStatus({ spec_id: 'spec_native_under', gpus: [{ index: 0, vram_measured_mb: 3000 }] }),
      // A card the spec does not declare adds nothing to any row.
      makeStatus({ spec_id: 'spec_other_index', gpus: [{ index: 1, vram_measured_mb: 7000 }] }),
    ];

    function renderVram(statusRows: RuntimeStatus[] = vramFrame) {
      return renderSection({
        mappings: Object.keys(vramSpecs).map((id) =>
          makeMapping({ id, gateway_model_name: `gw-${id}` }),
        ),
        specsByMappingId: vramSpecs,
        statusRows,
      });
    }

    async function expectCell(rowKey: string, column: string, text: string) {
      await waitFor(() =>
        expect(cellForColumn(`gw-${rowKey}`, column)).toHaveTextContent(new RegExp(`^${text}`)),
      );
    }

    it('shows a live measurement of a wsl spec in the GPU and VRAM columns before any write-back', async () => {
      renderVram();
      await expectCell('map_wsl_live', t.runtimeSpecGpus, '0: 9000 MB');
      await expectCell('map_wsl_live', t.runtimeSpecVramTotal, '9000 MB');
      expect(cellForColumn('gw-map_wsl_live', t.runtimeSpecVramTotal)).toHaveTextContent(
        t.runtimeStatusVRAMFromVM,
      );
    });

    it('keeps the max rule when the live figure is the smaller one', async () => {
      renderVram();
      await expectCell('map_native_under', t.runtimeSpecGpus, '0: 5000 MB');
      await expectCell('map_native_under', t.runtimeSpecVramTotal, '5000 MB');
    });

    it('ignores a live figure for a card the spec does not declare', async () => {
      renderVram();
      await expectCell('map_other_index', t.runtimeSpecGpus, '0: 0 MB');
      await expectCell('map_other_index', t.runtimeSpecVramTotal, '—');
    });

    it('drops back to the durable figure when a frame stops carrying VRAM', async () => {
      const { stream } = renderVram();
      await expectCell('map_wsl_live', t.runtimeSpecGpus, '0: 9000 MB');
      stream.push([makeStatus({ spec_id: 'spec_wsl_live', state: 'stopped' })]);
      await expectCell('map_wsl_live', t.runtimeSpecGpus, '0: 0 MB');
    });
  });

  describe('live RAM in the RAM column', () => {
    // Durable figures are 5000 measured / 4000 estimated unless stated.
    const liveSpecs = {
      map_live_over: makeSpec({
        configured: true,
        mapping_id: 'map_live_over',
        id: 'spec_live_over',
        ram_estimate_mb: 4000,
        ram_measured_mb: 5000,
      }),
      map_live_under: makeSpec({
        configured: true,
        mapping_id: 'map_live_under',
        id: 'spec_live_under',
        ram_estimate_mb: 4000,
        ram_measured_mb: 5000,
      }),
      map_live_only: makeSpec({
        configured: true,
        mapping_id: 'map_live_only',
        id: 'spec_live_only',
        ram_estimate_mb: 0,
        ram_measured_mb: 0,
      }),
      map_live_unmeasured: makeSpec({
        configured: true,
        mapping_id: 'map_live_unmeasured',
        id: 'spec_live_unmeasured',
        ram_estimate_mb: 4000,
        ram_measured_mb: 5000,
      }),
      map_live_zero: makeSpec({
        configured: true,
        mapping_id: 'map_live_zero',
        id: 'spec_live_zero',
        ram_estimate_mb: 4000,
        ram_measured_mb: 5000,
      }),
      map_live_allzero: makeSpec({
        configured: true,
        mapping_id: 'map_live_allzero',
        id: 'spec_live_allzero',
        ram_estimate_mb: 0,
        ram_measured_mb: 0,
      }),
      // It has an id, but the stream carries no row for it at all (before the
      // first frame, or after a gateway restart).
      map_no_live: makeSpec({
        configured: true,
        mapping_id: 'map_no_live',
        id: 'spec_no_live',
        ram_estimate_mb: 4000,
        ram_measured_mb: 5000,
      }),
    };

    const liveFrame = [
      makeStatus({ spec_id: 'spec_live_over', ram_measured_mb: 7000 }),
      makeStatus({ spec_id: 'spec_live_under', ram_measured_mb: 3000 }),
      makeStatus({ spec_id: 'spec_live_only', ram_measured_mb: 2500 }),
      makeStatus({ spec_id: 'spec_live_unmeasured' }),
      makeStatus({ spec_id: 'spec_live_zero', ram_measured_mb: 0 }),
      makeStatus({ spec_id: 'spec_live_allzero' }),
    ];

    function renderLive(statusRows: RuntimeStatus[] = liveFrame) {
      return renderSection({
        mappings: Object.keys(liveSpecs).map((id) =>
          makeMapping({ id, gateway_model_name: `gw-${id}` }),
        ),
        specsByMappingId: liveSpecs,
        statusRows,
      });
    }

    async function expectRam(rowKey: string, text: string) {
      await waitFor(() =>
        expect(cellForColumn(`gw-${rowKey}`, t.runtimeSpecRam)).toHaveTextContent(
          new RegExp(`^${text}$`),
        ),
      );
    }

    it('prefers a live measurement above the persisted figures', async () => {
      renderLive();
      // live 7000 over persisted 5000 and estimate 4000.
      await expectRam('map_live_over', '7000 MB');
      // A spec whose durable figures are both unknown still shows the live one.
      await expectRam('map_live_only', '2500 MB');
    });

    it('keeps the max rule when the live figure is the smaller one', async () => {
      renderLive();
      // live 3000 below persisted 5000: the larger durable figure stands.
      await expectRam('map_live_under', '5000 MB');
    });

    it('falls back to the durable value when the live status carries no RAM (absent or 0)', async () => {
      renderLive();
      // A frame without the key (an unmeasured process) and one carrying 0
      // (UNKNOWN, never "needs no RAM") both leave the durable max of 5000/4000.
      await expectRam('map_live_unmeasured', '5000 MB');
      await expectRam('map_live_zero', '5000 MB');
    });

    it('falls back to the durable value for a spec with no live status row', async () => {
      renderLive();
      await expectRam('map_no_live', '5000 MB');
    });

    it('renders an em-dash when the live status and both durable figures are 0', async () => {
      renderLive();
      await expectRam('map_live_allzero', '—');
    });

    it('follows each live frame, and drops back to the durable value when a frame stops carrying RAM', async () => {
      const { stream } = renderLive();
      await expectRam('map_live_over', '7000 MB');

      stream.push([makeStatus({ spec_id: 'spec_live_over', ram_measured_mb: 8200 })]);
      await expectRam('map_live_over', '8200 MB');

      // The process exited: the next frame has no RAM, so the column falls back
      // to the persisted 5000 instead of keeping the last live number.
      stream.push([makeStatus({ spec_id: 'spec_live_over', state: 'stopped' })]);
      await expectRam('map_live_over', '5000 MB');
    });

    it('sorts the column by the live-aware figure it displays, not the durable one', async () => {
      // Four specs whose order by the DISPLAYED figure (max of live, durable
      // measured and estimate) is different from their order by the durable
      // figures alone, and from the input order, and whose displayed figures are
      // all distinct so no assertion leans on a tie. A sort value that dropped
      // the live operand -- or let the live figure replace the durable one
      // instead of joining the max() -- would order these differently:
      //   spec  durable  live  displayed
      //   a     5000     --    5000
      //   b     4000     9000  9000   (live raises it)
      //   c     6000     --    6000
      //   d     8000     3000  8000   (a smaller live figure does not shrink it)
      // ascending by displayed: a, c, d, b   (durable only would give b, a, c, d;
      // live-replaces-durable would give d, a, c, b)
      const sortSpec = (key: string, measured: number) =>
        makeSpec({
          configured: true,
          mapping_id: `map_sort_${key}`,
          id: `spec_sort_${key}`,
          ram_estimate_mb: 0,
          ram_measured_mb: measured,
        });
      const sortSpecs = {
        map_sort_d: sortSpec('d', 8000),
        map_sort_a: sortSpec('a', 5000),
        map_sort_b: sortSpec('b', 4000),
        map_sort_c: sortSpec('c', 6000),
      };
      renderSection({
        mappings: Object.keys(sortSpecs).map((id) =>
          makeMapping({ id, gateway_model_name: `gw-${id}` }),
        ),
        specsByMappingId: sortSpecs,
        statusRows: [
          makeStatus({ spec_id: 'spec_sort_b', ram_measured_mb: 9000 }),
          makeStatus({ spec_id: 'spec_sort_d', ram_measured_mb: 3000 }),
        ],
      });
      // Wait for every cell to carry its displayed figure before sorting.
      await expectRam('map_sort_b', '9000 MB');
      await expectRam('map_sort_d', '8000 MB');
      await expectRam('map_sort_a', '5000 MB');
      await expectRam('map_sort_c', '6000 MB');

      const rowOrder = () =>
        screen
          .getAllByRole('row')
          .map((row) => /gw-map_sort_[a-d]/.exec(row.textContent ?? '')?.[0])
          .filter((name): name is string => name !== undefined);

      // First click: ascending by the displayed figure.
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecRam }));
      await waitFor(() =>
        expect(rowOrder()).toEqual([
          'gw-map_sort_a',
          'gw-map_sort_c',
          'gw-map_sort_d',
          'gw-map_sort_b',
        ]),
      );
      // Second click: descending.
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecRam }));
      await waitFor(() =>
        expect(rowOrder()).toEqual([
          'gw-map_sort_b',
          'gw-map_sort_d',
          'gw-map_sort_c',
          'gw-map_sort_a',
        ]),
      );
    });
  });

  it('reads the GPU-assignment column as off / arguments / environment variable per spec', async () => {
    renderSection({
      mappings: [
        makeMapping({ id: 'map_off', gateway_model_name: 'gw-off' }),
        makeMapping({ id: 'map_env', gateway_model_name: 'gw-env' }),
        makeMapping({ id: 'map_args', gateway_model_name: 'gw-args' }),
      ],
      specsByMappingId: {
        map_off: makeSpec({ configured: true, mapping_id: 'map_off', set_visible_devices: false }),
        map_env: makeSpec({
          configured: true,
          mapping_id: 'map_env',
          set_visible_devices: true,
          visible_devices_mode: 'env',
          gpus: [{ vendor: '', index: 0, vram_estimate_mb: 1000, vram_measured_mb: 0 }],
        }),
        map_args: makeSpec({
          configured: true,
          mapping_id: 'map_args',
          set_visible_devices: true,
          visible_devices_mode: 'args',
          args: ['--device', '${CUDA_DEVICES}'],
          gpus: [{ vendor: '', index: 0, vram_estimate_mb: 1000, vram_measured_mb: 0 }],
        }),
      },
    });

    await screen.findByText('gw-off');
    // Each row shows the enforcement mechanism directly, not a bare on/off.
    // A row's value cell fills in only after THAT row's spec loads (async,
    // per row), so await it WITHIN the row: a plain getByText races the load
    // and flakes in CI ("Unable to find an element with the text:
    // Umgebungsvariable" when the env row's value had not committed yet).
    expect(
      await inRowWith('gw-off').findByText(t.runtimeSpecVisibleDevicesValueOff),
    ).toBeInTheDocument();
    expect(
      await inRowWith('gw-env').findByText(t.runtimeSpecVisibleDevicesValueEnv),
    ).toBeInTheDocument();
    expect(
      await inRowWith('gw-args').findByText(t.runtimeSpecVisibleDevicesValueArgs),
    ).toBeInTheDocument();
    // The column header carries the renamed label.
    expect(screen.getAllByText(t.runtimeSpecSetVisibleDevices).length).toBeGreaterThanOrEqual(1);
  });

  it('shows the timeout warning banner when the backend reports one', async () => {
    renderSection({ warnings: ['timeout_ms_below_startup_timeout'] });
    expect(await screen.findByText(t.runtimeTimeoutWarning)).toBeInTheDocument();
  });

  // The binary-path/OS mismatch advisory: a spec's path is absolute for the
  // other platform than the one this server's agent reports. It rides the same
  // opaque-code channel as the timeout warning, so all that is pinned here is
  // that the code maps to a label instead of falling through to its raw wire
  // string -- and that two codes render as two banners.
  it('shows the binary-path/OS mismatch warning banner, alongside the timeout one', async () => {
    renderSection({ warnings: ['binary_path_os_mismatch'] });
    expect(await screen.findByText(t.runtimeBinaryPathOsMismatchWarning)).toBeInTheDocument();
    expect(screen.queryByText('binary_path_os_mismatch')).not.toBeInTheDocument();

    cleanup();
    renderSection({ warnings: ['timeout_ms_below_startup_timeout', 'binary_path_os_mismatch'] });
    expect(await screen.findByText(t.runtimeTimeoutWarning)).toBeInTheDocument();
    expect(screen.getByText(t.runtimeBinaryPathOsMismatchWarning)).toBeInTheDocument();
  });

  // The two launch-spec flavor advisories (a flavor the application does not
  // declare, and text flavors on a stable-diffusion.cpp spec) ride the same
  // opaque-code channel: each code maps to its own label, in both locales,
  // and neither falls through to its raw wire string.
  it('shows the two launch-spec flavor warning banners by their labels', async () => {
    renderSection({
      warnings: ['api_flavors_not_on_application', 'api_flavors_text_on_stable_diffusion'],
    });
    expect(await screen.findByText(t.runtimeFlavorNotOnApplicationWarning)).toBeInTheDocument();
    expect(screen.getByText(t.runtimeTextOnStableDiffusionWarning)).toBeInTheDocument();
    expect(screen.queryByText('api_flavors_not_on_application')).not.toBeInTheDocument();
    expect(screen.queryByText('api_flavors_text_on_stable_diffusion')).not.toBeInTheDocument();
    expect(messages.en.runtimeFlavorNotOnApplicationWarning).not.toBe(
      t.runtimeFlavorNotOnApplicationWarning,
    );
    expect(messages.en.runtimeTextOnStableDiffusionWarning).not.toBe(
      t.runtimeTextOnStableDiffusionWarning,
    );
  });
});

describe('RuntimeAdminSection vllm_sr launch-spec kind', () => {
  async function openCreate() {
    const rendered = renderSection({
      application: { ...application, api_flavors: ['openai', 'anthropic'] },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/vllm-sr/bin/vllm-srun' },
    });
    return rendered;
  }

  it('offers vllm_sr and shows its note as the type description, and only for it', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect(screen.queryByText(t.runtimeSpecTypeVllmSrNote)).not.toBeInTheDocument();
    await pickFlavorFormType(t.runtimeSpecTypeVllmSr);
    expect(screen.getByRole('combobox', { name: t.runtimeSpecType })).toHaveAccessibleDescription(
      t.runtimeSpecTypeVllmSrNote,
    );
    await pickFlavorFormType(t.runtimeSpecTypeLlamaCpp);
    expect(screen.queryByText(t.runtimeSpecTypeVllmSrNote)).not.toBeInTheDocument();
  });

  it('sets decisions with both coding modes disabled and sends type vllm_sr', async () => {
    const { putSpecs } = await openCreate();
    await pickFlavorFormType(t.runtimeSpecTypeVllmSr);
    expect(screen.getByRole('checkbox', { name: t.applicationFlavorDecisions })).toBeChecked();
    expect(flavorBoxes().openai).not.toBeChecked();
    expect(flavorBoxes().anthropic).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('vllm_sr');
    expect(putSpecs[0].body.api_flavors).toEqual(['decisions']);
    expect(putSpecs[0].body.responses_mode).toBe('disabled');
    expect(putSpecs[0].body.messages_mode).toBe('disabled');
    expect(putSpecs[0].body.decisions_mode).toBe('auto');
  });

  it('offers no passthrough for vllm_sr and turns a selected one into auto', async () => {
    const { putSpecs } = await openCreate();
    const field = () => screen.getByRole('combobox', { name: t.applicationDecisionsMode });
    fireEvent.click(screen.getByRole('checkbox', { name: t.applicationFlavorDecisions }));
    fireEvent.mouseDown(field());
    fireEvent.click(await screen.findByRole('option', { name: t.applicationModePassthrough }));
    expect(field()).toHaveTextContent(t.applicationModePassthrough);
    await pickFlavorFormType(t.runtimeSpecTypeVllmSr);
    expect(field()).toHaveTextContent(t.applicationDecisionsModeAuto);
    fireEvent.mouseDown(field());
    expect(screen.queryByRole('option', { name: t.applicationModePassthrough })).toBeNull();
    fireEvent.keyDown(screen.getByRole('listbox'), { key: 'Escape' });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.decisions_mode).toBe('auto');
  });

  it('renders the api_flavors_text_on_vllm_sr warning by its label in both locales', async () => {
    renderSection({ warnings: ['api_flavors_text_on_vllm_sr'] });
    expect(await screen.findByText(t.runtimeTextOnVllmSrWarning)).toBeInTheDocument();
    expect(screen.queryByText('api_flavors_text_on_vllm_sr')).not.toBeInTheDocument();
    expect(messages.en.runtimeTextOnVllmSrWarning).not.toBe(messages.de.runtimeTextOnVllmSrWarning);
  });
});

describe('RuntimeAdminSection sglang launch-spec kinds', () => {
  it('offers both types and shows each note only for its own type', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    const field = () => screen.getByRole('combobox', { name: t.runtimeSpecType });
    await pickFlavorFormType(t.runtimeSpecTypeSglang);
    expect(field()).toHaveAccessibleDescription(t.runtimeSpecTypeSglangNote);
    await pickFlavorFormType(t.runtimeSpecTypeSglangOmni);
    expect(field()).toHaveAccessibleDescription(t.runtimeSpecTypeSglangOmniNote);
    await pickFlavorFormType(t.runtimeSpecTypeLlamaCpp);
    expect(screen.queryByText(t.runtimeSpecTypeSglangNote)).not.toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecTypeSglangOmniNote)).not.toBeInTheDocument();
  });

  it('sets openai and openai_audio for sglang_omni and keeps the stock flavors for sglang', async () => {
    const { putSpecs } = renderSection({
      application: { ...application, api_flavors: ['openai', 'anthropic', 'openai_audio'] },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sglang/bin/sglang' },
    });
    await pickFlavorFormType(t.runtimeSpecTypeSglang);
    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).toBeChecked();
    await pickFlavorFormType(t.runtimeSpecTypeSglangOmni);
    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).not.toBeChecked();
    expect(flavorBoxes().audio).toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('sglang_omni');
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'openai_audio']);
    expect(putSpecs[0].body.responses_mode).toBe('disabled');
    expect(putSpecs[0].body.messages_mode).toBe('disabled');
  });

  it('renders the api_flavors_no_audio_on_sglang_omni warning by its label', async () => {
    renderSection({ warnings: ['api_flavors_no_audio_on_sglang_omni'] });
    expect(await screen.findByText(t.runtimeNoAudioOnSglangOmniWarning)).toBeInTheDocument();
    expect(screen.queryByText('api_flavors_no_audio_on_sglang_omni')).not.toBeInTheDocument();
    expect(messages.en.runtimeNoAudioOnSglangOmniWarning).not.toBe(
      messages.de.runtimeNoAudioOnSglangOmniWarning,
    );
  });
});

// The Strata template turns the visible-devices option on in args mode, so a
// Strata spec saves only with a GPU row and a config file carrying the card
// list -- what the run-config import writes. Adds both by hand.
function addStrataCardAndRunConfig() {
  fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
  fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecConfigFileAdd }));
  fireEvent.change(screen.getByLabelText(t.runtimeSpecConfigFileName), {
    target: { value: 'strata.json' },
  });
  fireEvent.change(screen.getByLabelText(t.runtimeSpecConfigFileContent), {
    target: { value: '{"gpu": "${HOST_GPU_IDS_MAIN_LAST}"}' },
  });
}

describe('RuntimeAdminSection strata launch-spec kind', () => {
  it('offers strata and shows its note as the type description, and only for it', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect(screen.queryByText(t.runtimeSpecTypeStrataNote)).not.toBeInTheDocument();
    await pickFlavorFormType(t.runtimeSpecTypeStrata);
    expect(screen.getByRole('combobox', { name: t.runtimeSpecType })).toHaveAccessibleDescription(
      t.runtimeSpecTypeStrataNote,
    );
    expect(screen.getByLabelText(t.runtimeSpecBinary)).toHaveAttribute(
      'placeholder',
      '%LOCALAPPDATA%\\Strata\\terminal\\current\\bin\\strata.cmd',
    );
    await pickFlavorFormType(t.runtimeSpecTypeLlamaCpp);
    expect(screen.queryByText(t.runtimeSpecTypeStrataNote)).not.toBeInTheDocument();
  });

  it('prefills exactly the template on a new spec and sends it', async () => {
    const { putSpecs } = renderSection({
      application: {
        ...application,
        api_flavors: ['openai', 'anthropic'],
        responses_mode: 'translate',
        messages_mode: 'translate',
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: {
        value: 'C:\\Users\\<user>\\AppData\\Local\\Strata\\terminal\\current\\bin\\strata.cmd',
      },
    });
    await pickFlavorFormType(t.runtimeSpecTypeStrata);
    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).toBeChecked();
    expect(screen.getByLabelText(t.runtimeSpecSetVisibleDevices)).toBeChecked();
    expect(
      screen.getByRole('combobox', { name: t.runtimeSpecVisibleDevicesMode }),
    ).toHaveTextContent(t.runtimeSpecVisibleDevicesModeArgs);
    addStrataCardAndRunConfig();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    const body = putSpecs[0].body;
    expect(body.type).toBe('strata');
    expect(body.args).toEqual([
      'serve',
      '--config',
      '${CONFIG_DIR}/strata.json',
      '--host',
      '127.0.0.1',
      '--port',
      '${PORT}',
      '--output',
      'jsonl',
      '--shutdown-timeout',
      '3',
    ]);
    expect(body.env).toEqual({ STRATA_API_KEY: '${API_TOKEN}' });
    // Enforced in args mode: the agent injects no CUDA_VISIBLE_DEVICES (which
    // would renumber the cards); the config's host-numbered gpu list restricts.
    expect(body.set_visible_devices).toBe(true);
    expect(body.visible_devices_mode).toBe('args');
    expect(body.startup_timeout_seconds).toBe(960);
    expect(body.api_flavors).toEqual(['openai', 'anthropic']);
    expect(body.responses_mode).toBe('passthrough');
    expect(body.messages_mode).toBe('passthrough');
    // Scheduling stays the stock create defaults: not pinned, on demand.
    expect(body.pinned).toBe(false);
    expect(body.idle_timeout_seconds).toBe(0);
    expect(body.admission_wait_timeout_seconds).toBe(0);
  });

  it('keeps args and env the operator already typed', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/strata/bin/strata' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: 'serve\n--port\n${PORT}' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
      target: { value: 'STRATA_API_KEY=${API_TOKEN}\nFOO=bar' },
    });
    await pickFlavorFormType(t.runtimeSpecTypeStrata);
    addStrataCardAndRunConfig();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.args).toEqual(['serve', '--port', '${PORT}']);
    expect(putSpecs[0].body.env).toEqual({ STRATA_API_KEY: '${API_TOKEN}', FOO: 'bar' });
    expect(putSpecs[0].body.startup_timeout_seconds).toBe(960);
  });

  it('does not prefill an existing spec switched to strata', async () => {
    const { putSpecs } = await openFlavorSpecEdit({
      binary: '/opt/strata/bin/strata',
      args: [],
      env: {},
      type: 'llama_cpp',
      startup_timeout_seconds: 180,
      api_flavors: ['openai'],
    });
    await pickFlavorFormType(t.runtimeSpecTypeStrata);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('strata');
    expect(putSpecs[0].body.args).toEqual([]);
    expect(putSpecs[0].body.env).toEqual({});
    expect(putSpecs[0].body.startup_timeout_seconds).toBe(180);
    expect(putSpecs[0].body.api_flavors).toEqual(['openai']);
  });

  it('lists the Strata row in the API-token backend table', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'set' });
    expect(screen.getByText(t.runtimeSpecApiTokenRowStrataEnv)).toBeInTheDocument();
  });
});

describe('RuntimeAdminSection decisions modes in the spec form', () => {
  const decisionsField = () => screen.getByRole('combobox', { name: t.applicationDecisionsMode });
  const systemOneField = () => screen.getByRole('combobox', { name: t.applicationSystemOneMode });

  async function openCreate(app?: Parameters<typeof renderSection>[0]) {
    const view = renderSection(app);
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    return view;
  }

  it('always sends both modes, at their defaults when untouched', async () => {
    const { putSpecs } = await openCreate();
    expect(decisionsField()).toHaveAttribute('aria-disabled', 'true');
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.decisions_mode).toBe('auto');
    expect(putSpecs[0].body.systemone_mode).toBe('auto');
  });

  it('sends the chosen modes once the decisions flavor is ticked', async () => {
    const { putSpecs } = await openCreate();
    fireEvent.click(screen.getByRole('checkbox', { name: t.applicationFlavorDecisions }));
    fireEvent.mouseDown(decisionsField());
    fireEvent.click(await screen.findByRole('option', { name: t.applicationModeTranslate }));
    fireEvent.mouseDown(systemOneField());
    fireEvent.click(await screen.findByRole('option', { name: t.applicationModeDisabled }));
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.decisions_mode).toBe('translate');
    expect(putSpecs[0].body.systemone_mode).toBe('disabled');
  });

  it('does not inherit the application modes into a new spec', async () => {
    const { putSpecs } = await openCreate({
      application: { ...application, decisions_mode: 'translate', systemone_mode: 'disabled' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.decisions_mode).toBe('auto');
    expect(putSpecs[0].body.systemone_mode).toBe('auto');
  });

  // Phase 1 compatibility: migration 107 stored systemone_mode passthrough on
  // every existing spec. A save that never touches the control must resend it,
  // with and without the decisions flavor, never the new default.
  it.each([
    ['with', ['openai', 'decisions']],
    ['without', ['openai']],
  ])(
    'resends a stored systemone_mode passthrough untouched %s the decisions flavor',
    async (_label, flavors) => {
      const { putSpecs } = await openApiTokenSpecEdit({
        api_flavors: flavors,
        systemone_mode: 'passthrough',
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.systemone_mode).toBe('passthrough');
    },
  );

  it('offers no System One translate for the llama.cpp type and resets a selected one to auto', async () => {
    const { putSpecs } = await openCreate();
    fireEvent.click(screen.getByRole('checkbox', { name: t.applicationFlavorDecisions }));
    fireEvent.mouseDown(systemOneField());
    fireEvent.click(await screen.findByRole('option', { name: t.applicationModeTranslate }));
    expect(systemOneField()).toHaveTextContent(t.applicationModeTranslate);

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));
    expect(systemOneField()).toHaveTextContent(t.applicationDecisionsModeAuto);
    fireEvent.mouseDown(systemOneField());
    expect(screen.queryByRole('option', { name: t.applicationModeTranslate })).toBeNull();
    fireEvent.keyDown(screen.getByRole('listbox'), { key: 'Escape' });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.systemone_mode).toBe('auto');
  });

  it('offers no passthrough for the llama.cpp type and turns a selected one into auto', async () => {
    const { putSpecs } = await openCreate();
    fireEvent.click(screen.getByRole('checkbox', { name: t.applicationFlavorDecisions }));
    fireEvent.mouseDown(decisionsField());
    fireEvent.click(await screen.findByRole('option', { name: t.applicationModePassthrough }));
    expect(decisionsField()).toHaveTextContent(t.applicationModePassthrough);

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));
    expect(decisionsField()).toHaveTextContent(t.applicationDecisionsModeAuto);
    fireEvent.mouseDown(decisionsField());
    expect(screen.queryByRole('option', { name: t.applicationModePassthrough })).toBeNull();
    fireEvent.keyDown(screen.getByRole('listbox'), { key: 'Escape' });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.decisions_mode).toBe('auto');
  });
});

describe('RuntimeAdminSection create (mapping + spec)', () => {
  async function openCreate() {
    const view = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    return view;
  }

  it('offers the RPC cluster block for a new spec with the llama.cpp type', async () => {
    const { putSpecs } = await openCreate();
    expect(screen.queryByRole('checkbox', { name: t.clusterEnabledLabel })).not.toBeInTheDocument();
    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/llama/server' },
    });

    // The device backend is set on the new spec already.
    expect(screen.getByRole('checkbox', { name: t.clusterEnabledLabel })).toBeEnabled();
    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.clusterDeviceBackend }));
    fireEvent.click(await screen.findByRole('option', { name: 'vulkan' }));

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toMatchObject({
      type: 'llama_cpp',
      device_backend: 'vulkan',
      cluster_enabled: false,
      cluster_members: [],
    });
  });

  it('offers the RPC cluster block for a new Auto spec whose binary resolves to llama.cpp', async () => {
    await openCreate();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/vllm' },
    });
    expect(screen.queryByRole('checkbox', { name: t.clusterEnabledLabel })).not.toBeInTheDocument();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/llama.cpp/bin/llama-server' },
    });
    expect(screen.getByRole('checkbox', { name: t.clusterEnabledLabel })).toBeEnabled();
    expect(screen.getByRole('combobox', { name: t.clusterDeviceBackend })).toBeInTheDocument();
  });

  // Fills a new llama.cpp head with one automatic member from the
  // application-scoped listing.
  async function fillNewHead(fakeApi: { applicationClusterCandidates: ReturnType<typeof vi.fn> }) {
    fakeApi.applicationClusterCandidates.mockResolvedValue({
      data: [{ server_id: 'srv_a', server_name: 'Alpha', compatible: true, rpc_binary: '/b' }],
      head_binary_known: true,
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/llama/llama-server' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '-m\n/m.gguf\n--rpc\n${RPC_SERVERS}' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecStartupTimeout), {
      target: { value: '600' },
    });
    fireEvent.click(screen.getByRole('checkbox', { name: t.clusterEnabledLabel }));
    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.clusterTransport }));
    fireEvent.click(await screen.findByRole('option', { name: t.clusterTransportRelay }));
    fireEvent.click(screen.getByRole('button', { name: t.clusterMemberAdd }));
    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.clusterMemberServer }));
    fireEvent.click(within(screen.getByRole('listbox')).getByRole('option', { name: 'Alpha' }));
    const confirm = screen.getByRole('button', { name: t.clusterMemberAddConfirm });
    await waitFor(() => expect(confirm).toBeEnabled());
    fireEvent.click(confirm);
    expect(await screen.findByTestId('cluster-member-row')).toHaveTextContent('Alpha');
  }

  it('creates a cluster head with its members in the first write', async () => {
    const { fakeApi, putSpecs } = await openCreate();
    await fillNewHead(fakeApi);
    expect(fakeApi.applicationClusterCandidates).toHaveBeenCalledWith(
      'app_1',
      'automatic',
      '/opt/llama/llama-server',
    );
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toMatchObject({
      cluster_enabled: true,
      rpc_transport: 'relay',
      startup_timeout_seconds: 600,
    });
    expect(putSpecs[0].body.cluster_members?.map((m) => m.server_id)).toEqual(['srv_a']);
  });

  it('keeps the form, members included, as the Edit of the new mapping when the first write is refused', async () => {
    const { fakeApi, putSpecs, created } = await openCreate();
    await fillNewHead(fakeApi);
    fakeApi.putRuntimeSpec.mockRejectedValueOnce(
      new PortalApiError(400, 'runtime_spec.cluster_member_no_matching_binary', 'server "Alpha"'),
    );
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    expect(
      await screen.findByText(new RegExp(t.errorClusterMemberNoMatchingBinary)),
    ).toBeInTheDocument();
    // Still the form, now the Edit of the mapping the create made, with
    // every entry kept.
    expect(screen.getByTestId('cluster-member-row')).toHaveTextContent('Alpha');
    expect((screen.getByLabelText(t.runtimeSpecArgs) as HTMLTextAreaElement).value).toContain(
      '${RPC_SERVERS}',
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].mappingId).toBe('map_created');
    expect(putSpecs[0].body.cluster_members?.map((m) => m.server_id)).toEqual(['srv_a']);
    // The re-save is an edit of that mapping, never a second create.
    expect(created).toHaveLength(1);
  });

  it('creates a mapping+spec through the form', async () => {
    const { created, putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));

    // Only the app model name is entered on create; the gateway name is derived
    // from it (see the "derives the gateway name" test for the ownership rule).
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '--model\n/models/a model.gguf\n--port\n${PORT}' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
      target: { value: 'CUDA_VISIBLE_DEVICES=0\nTOKEN=${AGENT_ENV:MY_TOKEN}' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(created).toHaveLength(1));
    // Both names equal the app value: the gateway name is derived, not typed.
    expect(created[0].gateway_model_name).toBe('app-new');
    expect(created[0].app_model_name).toBe('app-new');

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].mappingId).toBe('map_created');
    // one argument per line, including the one that legitimately contains a space
    expect(putSpecs[0].body.args).toEqual(['--model', '/models/a model.gguf', '--port', '${PORT}']);
    expect(putSpecs[0].body.env).toEqual({
      CUDA_VISIBLE_DEVICES: '0',
      TOKEN: '${AGENT_ENV:MY_TOKEN}',
    });
    expect(putSpecs[0].body.binary).toBe('/usr/bin/llama-server');

    // Back on the specs list (the create action button only shows there).
    expect(await screen.findByRole('button', { name: t.runtimeSpecCreate })).toBeInTheDocument();
  });

  it('shows the API-variant controls in the spec create form', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    // The two mode dropdowns, labeled for Codex (Responses) and Claude Code (Messages).
    expect(screen.getByLabelText(t.applicationResponsesMode)).toBeInTheDocument();
    expect(screen.getByLabelText(t.applicationMessagesMode)).toBeInTheDocument();
    // The flavor checkboxes come along too (shared component owns them).
    expect(screen.getByRole('checkbox', { name: 'openai' })).toBeInTheDocument();
    expect(screen.getByRole('checkbox', { name: 'anthropic' })).toBeInTheDocument();
  });

  it('pre-fills the API-variant controls from the parent app on create', async () => {
    renderSection({
      application: {
        ...application,
        api_flavors: ['openai'],
        responses_mode: 'translate',
        messages_mode: 'disabled',
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    // openai checked, anthropic unchecked (unchecked => its dropdown is disabled+Deaktiviert per area 05).
    expect(screen.getByRole('checkbox', { name: 'openai' })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'anthropic' })).not.toBeChecked();
    // Codex mode shows the app's stored 'translate'.
    expect(screen.getByRole('combobox', { name: t.applicationResponsesMode })).toHaveTextContent(
      t.applicationModeTranslate,
    );
  });

  it('sends api_flavors + responses_mode + messages_mode in the spec PUT body', async () => {
    const { created, putSpecs } = renderSection({
      application: {
        ...application,
        api_flavors: ['openai', 'anthropic'],
        responses_mode: 'passthrough',
        messages_mode: 'translate',
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic']);
    expect(putSpecs[0].body.responses_mode).toBe('passthrough');
    expect(putSpecs[0].body.messages_mode).toBe('translate');
    expect(created).toHaveLength(1);
  });

  // The launch spec's own flavor authority must be able to carry
  // openai_images too: the images relay refuses an agent-launched child whose
  // spec does not declare it, whatever its parent application declares.
  it('sends openai_images in the spec PUT body once its checkbox is ticked', async () => {
    const { putSpecs } = renderSection({
      application: { ...application, api_flavors: ['openai', 'anthropic'] },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    const images = screen.getByRole('checkbox', { name: t.applicationFlavorOpenaiImages });
    // Opt-in: the parent application does not declare it, so it starts unticked.
    expect(images).not.toBeChecked();
    fireEvent.click(images);
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd-server/sd-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic', 'openai_images']);
  });

  // openai_images is opt-in on the spec too. A server_agent parent declares
  // it for its image children, and copying it into every new spec would make
  // each new text model's spec admit image requests by default.
  it('does not carry the parent application openai_images into a new spec', async () => {
    const { putSpecs } = renderSection({
      application: { ...application, api_flavors: ['openai', 'anthropic', 'openai_images'] },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect(
      screen.getByRole('checkbox', { name: t.applicationFlavorOpenaiImages }),
    ).not.toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'openai' })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'anthropic' })).toBeChecked();
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic']);
  });

  // The opt-in exclusion above assumes a parent that ALSO offers a text
  // flavor, so the operator has something left to tick for a fresh text
  // model. Under a parent whose flavors are EXACTLY [openai_images] that
  // assumption fails: dropping it would open a new spec with every flavor
  // unticked, a state the launch-spec form refuses to save
  // (runtimeSpecFlavorsRequired), so the first save of an images-only child
  // would wait on the operator finding and ticking openai_images. Inherit
  // openai_images as-is when the parent has no text flavor to fall back to.
  it('inherits openai_images into a new spec when the parent application is images-only', async () => {
    const { putSpecs } = renderSection({
      application: { ...application, api_flavors: ['openai_images'] },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect(screen.getByRole('checkbox', { name: t.applicationFlavorOpenaiImages })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'openai' })).not.toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'anthropic' })).not.toBeChecked();
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd-server/sd-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai_images']);
  });

  it('defaults visible_devices_mode to env in the spec PUT body', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.visible_devices_mode).toBe('env');
  });

  describe('wsl execution mode', () => {
    const wslReport = makeReport({
      agent_version: '0.19.0',
      agent_features: ['runtime_manager', 'runtime_exec_wsl'],
    });
    const wslSpec = (over: Partial<RuntimeSpec> = {}) =>
      makeSpec({
        configured: true,
        id: 'spec_1',
        mapping_id: 'map_1',
        binary: '/opt/llama/llama-server',
        work_dir: '/opt/llama',
        execution_mode: 'wsl',
        wsl_distro: 'Ubuntu-24.04',
        ...over,
      });

    describe('binary picker fills mode and distro', () => {
      const native = {
        path: '/opt/llama/llama-server',
        kind: 'llama_server',
        version: 'b1',
        version_override: '',
        effective_version: 'b1',
        build: '',
        commit: '',
        version_source: 'agent',
        source: 'agent',
        allowed: true,
        reported_at: '',
        execution: 'native',
        distro: '',
        exec_path: '/opt/llama/llama-server',
      } satisfies ServerBinary;
      const wslRow = (distro: string) =>
        ({
          ...native,
          path: `wsl://${distro}/home/ai/venv/bin/vllm`,
          kind: 'vllm',
          execution: 'wsl',
          distro,
          exec_path: '/home/ai/venv/bin/vllm',
        }) satisfies ServerBinary;
      const binaries = [native, wslRow('Ubuntu-24.04'), wslRow('Debian')];

      async function openForm() {
        const out = renderSection({ report: wslReport, binaries });
        fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
        fireEvent.change(screen.getByLabelText(t.mappingAppName), {
          target: { value: 'app-new' },
        });
        return out;
      }
      const modeSelect = () => screen.getByRole('combobox', { name: t.runtimeSpecExecutionMode });

      it('sets path, mode and distro from a WSL option, and mode native from a native one', async () => {
        const { putSpecs } = await openForm();
        fireEvent.mouseDown(await screen.findByLabelText(t.runtimeSpecBinary));
        fireEvent.click(
          (await screen.findByText('WSL2 · Ubuntu-24.04')).closest('li') as HTMLElement,
        );
        const field = (await screen.findByLabelText(t.runtimeSpecBinaryLinux)) as HTMLInputElement;
        expect(field.value).toBe('/home/ai/venv/bin/vllm');
        expect(modeSelect().textContent).toContain(t.runtimeSpecExecutionModeWSL);
        expect((screen.getByLabelText(t.runtimeSpecWSLDistro) as HTMLInputElement).value).toBe(
          'Ubuntu-24.04',
        );
        fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
        await waitFor(() => expect(putSpecs).toHaveLength(1));
        expect(putSpecs[0].body.binary).toBe('/home/ai/venv/bin/vllm');
        expect(putSpecs[0].body.execution_mode).toBe('wsl');
        expect(putSpecs[0].body.wsl_distro).toBe('Ubuntu-24.04');
      });

      it('switches back to native when a native option is chosen', async () => {
        await openForm();
        fireEvent.mouseDown(await screen.findByLabelText(t.runtimeSpecBinary));
        fireEvent.click(
          (await screen.findByText('WSL2 · Ubuntu-24.04')).closest('li') as HTMLElement,
        );
        fireEvent.mouseDown(await screen.findByLabelText(t.runtimeSpecBinaryLinux));
        fireEvent.click(await screen.findByText('/opt/llama/llama-server'));
        expect(modeSelect().textContent).toContain(t.runtimeSpecExecutionModeNative);
        expect(screen.queryByLabelText(t.runtimeSpecWSLDistro)).toBeNull();
        expect(
          ((await screen.findByLabelText(t.runtimeSpecBinary)) as HTMLInputElement).value,
        ).toBe('/opt/llama/llama-server');
      });

      it('takes the distro of the chosen row when two distros share a path', async () => {
        await openForm();
        fireEvent.mouseDown(await screen.findByLabelText(t.runtimeSpecBinary));
        fireEvent.click((await screen.findByText('WSL2 · Debian')).closest('li') as HTMLElement);
        expect((screen.getByLabelText(t.runtimeSpecWSLDistro) as HTMLInputElement).value).toBe(
          'Debian',
        );
      });

      it('leaves mode and distro alone when a free path is typed', async () => {
        await openForm();
        fireEvent.mouseDown(await screen.findByLabelText(t.runtimeSpecBinary));
        fireEvent.click(
          (await screen.findByText('WSL2 · Ubuntu-24.04')).closest('li') as HTMLElement,
        );
        fireEvent.change(await screen.findByLabelText(t.runtimeSpecBinaryLinux), {
          target: { value: '/somewhere/else' },
        });
        expect(modeSelect().textContent).toContain(t.runtimeSpecExecutionModeWSL);
        expect((screen.getByLabelText(t.runtimeSpecWSLDistro) as HTMLInputElement).value).toBe(
          'Ubuntu-24.04',
        );
      });
    });

    it('defaults execution_mode to native', async () => {
      const { putSpecs } = renderSection({ report: wslReport });
      fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
      fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
      fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
        target: { value: '/usr/bin/llama-server' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.execution_mode).toBe('native');
      expect(putSpecs[0].body.wsl_distro).toBe('');
    });

    it('sends execution_mode and wsl_distro in the spec PUT body', async () => {
      const { putSpecs } = renderSection({ report: wslReport });
      fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
      fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
      fireEvent.mouseDown(
        await screen.findByRole('combobox', { name: t.runtimeSpecExecutionMode }),
      );
      fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecExecutionModeWSL }));
      fireEvent.change(screen.getByLabelText(t.runtimeSpecBinaryLinux), {
        target: { value: '/opt/llama/llama-server' },
      });
      fireEvent.change(screen.getByLabelText(t.runtimeSpecWSLDistro), {
        target: { value: ' Ubuntu-24.04 ' },
      });
      expect(screen.getByText(t.runtimeSpecWSLHint)).toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.execution_mode).toBe('wsl');
      expect(putSpecs[0].body.wsl_distro).toBe('Ubuntu-24.04');
    });

    it('shows the execution-mode select only when the agent declares runtime_exec_wsl', async () => {
      const spec = { map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }) };
      const first = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: spec,
        report: makeReport({ agent_version: '0.18.2', agent_features: ['runtime_manager'] }),
      });
      fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
      await screen.findByLabelText(t.runtimeSpecBinary);
      expect(
        screen.queryByRole('combobox', { name: t.runtimeSpecExecutionMode }),
      ).not.toBeInTheDocument();
      first.unmount();

      renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: spec,
        report: wslReport,
      });
      fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
      expect(
        await screen.findByRole('combobox', { name: t.runtimeSpecExecutionMode }),
      ).toBeInTheDocument();
    });

    it('keeps a wsl spec editable and warns when the agent lacks runtime_exec_wsl', async () => {
      renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: wslSpec() },
        report: makeReport({ agent_version: '0.18.2', agent_features: ['runtime_manager'] }),
      });
      fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
      expect(
        await screen.findByRole('combobox', { name: t.runtimeSpecExecutionMode }),
      ).toHaveTextContent(t.runtimeSpecExecutionModeWSL);
      expect(screen.getByLabelText(t.runtimeSpecWSLDistro)).toHaveValue('Ubuntu-24.04');
      expect(screen.getByText(t.runtimeSpecWSLAgentUnsupported)).toBeInTheDocument();
    });

    it('labels binary and work dir as Linux paths in WSL mode', async () => {
      renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: wslSpec() },
        report: wslReport,
      });
      fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
      expect(await screen.findByLabelText(t.runtimeSpecBinaryLinux)).toBeInTheDocument();
      expect(screen.getByLabelText(t.runtimeSpecWorkDirLinux)).toBeInTheDocument();
      expect(screen.queryByText(t.runtimeSpecWSLAgentUnsupported)).not.toBeInTheDocument();
    });

    it('shows how each spec runs in its own execution column', async () => {
      renderSection({
        mappings: [
          makeMapping({ id: 'map_1', gateway_model_name: 'gw-wsl' }),
          makeMapping({ id: 'map_2', gateway_model_name: 'gw-native' }),
        ],
        specsByMappingId: {
          map_1: wslSpec(),
          map_2: makeSpec({
            configured: true,
            id: 'spec_2',
            mapping_id: 'map_2',
            binary: '/opt/llama/llama-server',
            execution_mode: 'native',
          }),
        },
        report: wslReport,
      });
      await screen.findByText('gw-wsl');
      expect(
        screen.getByRole('columnheader', { name: t.runtimeSpecExecutionMode }),
      ).toBeInTheDocument();
      const wslRow = screen.getByText('gw-wsl').closest('tr') as HTMLElement;
      expect(within(wslRow).getByText(t.runtimeExecutionWSL)).toBeInTheDocument();
      expect(within(wslRow).getByText('Ubuntu-24.04')).toBeInTheDocument();
      const nativeRow = screen.getByText('gw-native').closest('tr') as HTMLElement;
      expect(within(nativeRow).getByText(t.runtimeSpecExecutionModeNative)).toBeInTheDocument();
      expect(within(nativeRow).queryByText(t.runtimeExecutionWSL)).not.toBeInTheDocument();
    });

    it('labels a wsl spec measured VRAM as attributed from the WSL VM', async () => {
      renderSection({
        mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-wsl' })],
        specsByMappingId: {
          map_1: wslSpec({
            gpus: [{ vendor: '', index: 0, vram_estimate_mb: 8000, vram_measured_mb: 9000 }],
          }),
        },
        report: wslReport,
      });
      await screen.findByText('gw-wsl');
      expect(await screen.findByText(t.runtimeStatusVRAMFromVM)).toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecEditAction }));
      expect(
        await screen.findByText(
          `${t.runtimeSpecVramMeasured}: 9000 MB (${t.runtimeStatusVRAMFromVM})`,
        ),
      ).toBeInTheDocument();
    });

    it('does not label a wsl spec VRAM as attributed from the WSL VM before anything was measured', async () => {
      renderSection({
        mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-wsl' })],
        specsByMappingId: {
          map_1: wslSpec({
            gpus: [{ vendor: '', index: 0, vram_estimate_mb: 8000, vram_measured_mb: 0 }],
          }),
        },
        report: wslReport,
      });
      await screen.findByText('gw-wsl');
      expect(await screen.findByText(t.runtimeExecutionWSL)).toBeInTheDocument();
      expect(screen.queryByText(t.runtimeStatusVRAMFromVM)).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecEditAction }));
      expect(await screen.findByText(`${t.runtimeSpecVramMeasured}: 0 MB`)).toBeInTheDocument();
      expect(screen.queryByText(new RegExp(t.runtimeStatusVRAMFromVM))).not.toBeInTheDocument();
    });
  });

  it('rejects a reserved env key before ever calling the API', async () => {
    const { created, putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
      target: { value: 'PATH=/custom' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    expect(await screen.findByText(t.runtimeSpecEnvReserved)).toBeInTheDocument();
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  // The agent reserves six base-environment names, not two, and folds case
  // before comparing -- Windows resolves environment names case-insensitively,
  // so `Path` and `SystemRoot` (the only spellings a Windows operator types)
  // are the same variables. A mirror that knew only exact `PATH`/`HOME` let
  // those save and fail later at process start as `not_permitted`.
  it.each(['Path', 'SystemRoot', 'userprofile', 'LOCALAPPDATA', 'windir', 'hOmE'])(
    'rejects the reserved env key %s in the spelling an operator would type',
    async (key) => {
      const { created, putSpecs } = renderSection();
      fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
      fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
      fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
        target: { value: '/usr/bin/llama-server' },
      });
      fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
        target: { value: `${key}=C:\\attacker\\bin` },
      });

      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

      expect(await screen.findByText(t.runtimeSpecEnvReserved)).toBeInTheDocument();
      expect(created).toHaveLength(0);
      expect(putSpecs).toHaveLength(0);
    },
  );

  // The other half of the same rule: the variables deliberately left OUT of
  // the agent's base stay settable, because they are the operator's only lever
  // for redirecting a child's home or cache once HOME is reserved. ${MODEL}
  // rides along here since it must reach the agent untouched.
  it('accepts the cache/home redirection keys the agent deliberately does not reserve', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '--alias\n${MODEL}' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
      target: { value: 'HF_HOME=D:\\models\\hf\nTEMP=D:\\models\\tmp\nMODEL_TAG=${MODEL}' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.args).toEqual(['--alias', '${MODEL}']);
    expect(putSpecs[0].body.env).toEqual({
      HF_HOME: 'D:\\models\\hf',
      TEMP: 'D:\\models\\tmp',
      MODEL_TAG: '${MODEL}',
    });
  });

  it('reports a partial failure honestly when the spec write fails after the mapping was created', async () => {
    const mappings = [makeMapping({ id: 'map_1' })];
    const fakeApi = {
      mappings: vi.fn(async () => ({ data: mappings })),
      createMapping: vi.fn(async () => makeMapping({ id: 'map_created' })),
      updateMapping: vi.fn(async (id: string, body: UpdateMappingRequest) =>
        makeMapping({ id, ...(body as Partial<PortalModelMapping>) }),
      ),
      deleteMapping: vi.fn(async () => ({ ok: true })),
      runtimeSpec: vi.fn(async (mappingId: string) => unconfiguredSpec(mappingId)),
      putRuntimeSpec: vi.fn(async () => {
        throw new Error('boom');
      }),
      deleteRuntimeSpec: vi.fn(async () => ({ ok: true })),
      runtimeCoresidency: vi.fn(async () => ({ mode: 'opt_out' as const, pairs: [] })),
      putRuntimeCoresidency: vi.fn(async () => ({ mode: 'opt_out' as const, pairs: [] })),
      runtimeWarnings: vi.fn(async () => ({ warnings: [] })),
      gpuBudgets: vi.fn(async () => ({ budgets: [] })),
      putGpuBudgets: vi.fn(async () => ({ budgets: [] })),
      runtimeReport: vi.fn(async () => ({
        available: false,
        agent_version: '',
        agent_features: [],
      })),
      subscribeRuntimeStatus: vi.fn(() => () => {}),
      subscribeRuntimeLogs: vi.fn(() => () => {}),
      updateServer: vi.fn(async (id: string, body: UpdateServerRequest) => ({
        ...server,
        id,
        runtime_max_processes: body.runtime_max_processes,
      })),
      serverHardware: vi.fn(async () => ({ available: false }) as HardwareResponse),
      activeBenchmarks: vi.fn(async () => []),
      benchmarkStatus: vi.fn(async () => idleBenchmark),
      probeMappingContext: vi.fn(async () => idleBenchmark),
      probeMappingVram: vi.fn(async () => idleBenchmark),
      // Structural only: the widened api Pick makes these part of the shape this
      // fake must satisfy. This test never opens the benchmark sub-view.
      applications: vi.fn(async () => ({ data: [] })),
      benchmarkServer: vi.fn(async () => idleBenchmark),
      benchmarkApplication: vi.fn(async () => idleBenchmark),
      benchmarkMapping: vi.fn(async () => idleBenchmark),
      mappingBenchmarks: vi.fn(async () => []),
      subscribeBenchmark: vi.fn(() => () => {}),
      rpcMemberSpecs: vi.fn(async () => ({ data: [] })),
      serverAdminGroupCandidates: vi.fn(async () => []),
      createRPCMemberSpec: vi.fn(async () => ({}) as never),
      updateRPCMemberSpec: vi.fn(async () => ({}) as never),
      deleteRPCMemberSpec: vi.fn(async () => undefined),
      serverBinaries: vi.fn(async () => ({ data: [] })),
      createServerBinary: vi.fn(async () => ({}) as never),
      updateServerBinary: vi.fn(async () => ({}) as never),
      deleteServerBinary: vi.fn(async () => undefined),
      clusterCandidates: vi.fn(async () => ({ data: [] })),
      applicationClusterCandidates: vi.fn(async () => ({ data: [] })),
      resetClusterMemberUsage: vi.fn(async () => ({}) as never),
      dismissGpuVendorNote: vi.fn(async () => undefined),
      startRuntime: vi.fn(async () => ({ instance: 0, state: 'running' as const })),
      stopRuntime: vi.fn(async () => ({ instance: 0, state: 'stopping' as const })),
    };

    render(
      <ToastProvider>
        <RuntimeAdminSection t={t} api={fakeApi} server={server} application={application} />
      </ToastProvider>,
    );

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    // The mapping WAS created; the toast says so rather than leaving the
    // operator guessing which half landed.
    expect(
      await screen.findByText(t.runtimeSpecPartialFailure, { exact: false }),
    ).toBeInTheDocument();
    expect(fakeApi.createMapping).toHaveBeenCalledTimes(1);
  });
});

// An empty flavor list is not an honest save: the backend stores [] as
// [openai, anthropic], so a form showing nothing ticked would save a text
// candidate -- on a stable_diffusion_cpp spec, the trap its operator unticked
// the text flavors to avoid. The launch-spec form refuses it, like the
// application form.
describe('RuntimeAdminSection refuses a spec save with no flavor ticked', () => {
  const untickAll = () => {
    for (const name of ['openai', 'anthropic']) {
      const box = screen.getByRole('checkbox', { name });
      if ((box as HTMLInputElement).checked) fireEvent.click(box);
    }
  };
  const fillCreate = () => {
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
  };

  it('does not create with every flavor unticked, and says why next to the flavors', async () => {
    const { created, putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fillCreate();
    untickAll();
    expect(screen.getByText(t.runtimeSpecFlavorsRequired)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    // Give a submit that should not happen every chance to happen.
    await new Promise((resolve) => setTimeout(resolve, 0));
    // Refused BEFORE the mapping write, so no half-created mapping is left.
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
    expect(screen.getByRole('group', { name: t.applicationFlavors })).toHaveAccessibleDescription(
      t.runtimeSpecFlavorsRequired,
    );
  });

  it('moves focus to the flavor group when it refuses, and again on a second refusal', async () => {
    const { created } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fillCreate();
    untickAll();
    const submit = screen.getByRole('button', { name: t.runtimeSpecCreate });
    const group = screen.getByRole('group', { name: t.applicationFlavors });

    submit.focus();
    fireEvent.click(submit);
    await waitFor(() => expect(group).toHaveFocus());

    submit.focus();
    expect(group).not.toHaveFocus();
    fireEvent.click(submit);
    await waitFor(() => expect(group).toHaveFocus());
    expect(created).toHaveLength(0);
  });

  it('shows no error before the group is touched or a save refused', async () => {
    renderSection({ application: { ...application, api_flavors: [] } });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    // The form opens with nothing ticked (a legacy parent), and says nothing yet.
    expect(screen.getByRole('checkbox', { name: 'openai' })).not.toBeChecked();
    expect(screen.queryByText(t.runtimeSpecFlavorsRequired)).not.toBeInTheDocument();
  });

  it('clears the message and creates once a flavor is ticked again', async () => {
    const { created, putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fillCreate();
    untickAll();
    fireEvent.click(screen.getByRole('checkbox', { name: t.applicationFlavorOpenaiImages }));
    expect(screen.queryByText(t.runtimeSpecFlavorsRequired)).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(created).toHaveLength(1);
    expect(putSpecs[0].body.api_flavors).toEqual(['openai_images']);
  });

  it('does not save an edit with every flavor unticked', async () => {
    const { updatedMappings, putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, mapping_id: 'map_1', binary: '/usr/bin/llama-server' }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    untickAll();
    const submit = screen.getByRole('button', { name: t.save });
    const group = screen.getByRole('group', { name: t.applicationFlavors });

    submit.focus();
    fireEvent.click(submit);
    await waitFor(() => expect(group).toHaveFocus());
    expect(group).toHaveAccessibleDescription(t.runtimeSpecFlavorsRequired);

    submit.focus();
    expect(group).not.toHaveFocus();
    fireEvent.click(submit);
    await waitFor(() => expect(group).toHaveFocus());
    // Refused BEFORE the mapping PATCH as well as the spec PUT.
    expect(updatedMappings).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  // The message comes through the `t` prop like every other string, so the
  // English form shows its own text, not the German one.
  it('shows the refusal at the group in English too, on Create and on Edit', async () => {
    const en = messages.en;
    const { created, updatedMappings, putSpecs, rerenderWithLocale } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, mapping_id: 'map_1', binary: '/usr/bin/llama-server' }),
      },
    });
    await screen.findByText('gw-model');
    rerenderWithLocale(en);

    fireEvent.click(await screen.findByRole('button', { name: en.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(en.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(en.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    untickAll();
    fireEvent.click(screen.getByRole('button', { name: en.runtimeSpecCreate }));
    const createGroup = screen.getByRole('group', { name: en.applicationFlavors });
    await waitFor(() => expect(createGroup).toHaveFocus());
    expect(createGroup).toHaveAccessibleDescription(en.runtimeSpecFlavorsRequired);
    expect(created).toHaveLength(0);

    fireEvent.click(screen.getByRole('button', { name: en.cancel }));
    fireEvent.click(await screen.findByRole('button', { name: en.runtimeSpecEditAction }));
    await screen.findByLabelText(en.runtimeSpecBinary);
    untickAll();
    fireEvent.click(screen.getByRole('button', { name: en.save }));
    const editGroup = screen.getByRole('group', { name: en.applicationFlavors });
    await waitFor(() => expect(editGroup).toHaveFocus());
    expect(editGroup).toHaveAccessibleDescription(en.runtimeSpecFlavorsRequired);
    expect(updatedMappings).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  // A spec stored with [] (only a direct database write produces one) opens
  // as stored: nothing ticked and no error, but it does not save until a
  // flavor is ticked.
  it('opens a stored [] spec as stored, without the error, and refuses to save it', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          api_flavors: [],
        }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    expect(screen.getByRole('checkbox', { name: 'openai' })).not.toBeChecked();
    expect(screen.queryByText(t.runtimeSpecFlavorsRequired)).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(putSpecs).toHaveLength(0);
    expect(screen.getByText(t.runtimeSpecFlavorsRequired)).toBeInTheDocument();
  });

  // A default parent's flavors are non-empty, so reopening the form would
  // hide the error anyway (specApiFlavors is re-derived from the parent and
  // is non-empty either way) -- that would pass whether or not a stale
  // `touched` from the earlier refusal survived. A LEGACY parent with no
  // flavors of its own is what actually exercises the reset: reopening
  // re-derives an EMPTY specApiFlavors again, so the error stays hidden only
  // if `touched` was really cleared.
  it('forgets a refusal when the form is opened again', async () => {
    renderSection({ application: { ...application, api_flavors: [] } });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    // Nothing to untick: the legacy parent already opens the form empty.
    fillCreate();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    expect(await screen.findByText(t.runtimeSpecFlavorsRequired)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.cancel }));
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect(screen.queryByText(t.runtimeSpecFlavorsRequired)).not.toBeInTheDocument();
  });

  // Same reset, same reason, on the edit form's own touched flag
  // (openEdit's setSpecFlavorsTouched(false)). Only a spec STORED with []
  // (never something a form save can produce) opens with nothing ticked, so
  // it is what reopening has to re-derive an empty selection from.
  it('forgets a refusal when the edit form is opened again', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          api_flavors: [],
        }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(screen.getByText(t.runtimeSpecFlavorsRequired)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.cancel }));
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    expect(screen.queryByText(t.runtimeSpecFlavorsRequired)).not.toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });
});

// A mapping without a spec row routes on its application's flavors and modes
// until the first spec write (targetFrom's no-spec fallback). Edit of such a
// mapping -- also the documented retry after a failed Create -- starts from
// those values through the same template Create uses, and with Enabled
// ticked as Create opens, instead of the GET's zero values: [] (which the form
// refuses to save), "" (which the backend stores as passthrough) and
// `enabled: false`.
describe('RuntimeAdminSection Edit of a mapping without a spec', () => {
  async function openEditOfSpecless(parent: Partial<PortalApplication>) {
    const handles = renderSection({
      application: { ...application, ...parent },
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: unconfiguredSpec('map_1') },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    return handles;
  }

  it('opens with the parent flavors and modes, and an untouched save sends them', async () => {
    const { putSpecs } = await openEditOfSpecless({
      api_flavors: ['openai'],
      responses_mode: 'translate',
      messages_mode: 'disabled',
    });
    expect(screen.getByRole('checkbox', { name: 'openai' })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'anthropic' })).not.toBeChecked();
    expect(screen.getByRole('combobox', { name: t.applicationResponsesMode })).toHaveTextContent(
      t.applicationModeTranslate,
    );
    expect(screen.queryByText(t.runtimeSpecFlavorsRequired)).not.toBeInTheDocument();

    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai']);
    expect(putSpecs[0].body.responses_mode).toBe('translate');
    expect(putSpecs[0].body.messages_mode).toBe('disabled');
  });

  it('leaves openai_images out when the parent also has a text flavor, as Create does', async () => {
    const { putSpecs } = await openEditOfSpecless({
      api_flavors: ['openai', 'anthropic', 'openai_images'],
    });
    expect(
      screen.getByRole('checkbox', { name: t.applicationFlavorOpenaiImages }),
    ).not.toBeChecked();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic']);
  });

  it('keeps openai_images for an images-only parent, as Create does', async () => {
    const { putSpecs } = await openEditOfSpecless({ api_flavors: ['openai_images'] });
    expect(screen.getByRole('checkbox', { name: t.applicationFlavorOpenaiImages })).toBeChecked();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai_images']);
  });

  // The GET's `enabled: false` is a zero value like its [] and "", and the
  // Create this Edit retries opens with Enabled ticked.
  it('opens with Enabled ticked, as Create does, and an untouched save sends it', async () => {
    const { putSpecs } = await openEditOfSpecless({});
    expect(screen.getByRole('checkbox', { name: t.runtimeSpecEnabled })).toBeChecked();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.enabled).toBe(true);
  });

  it('opens a configured spec stored disabled as stored, with Enabled unticked', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          enabled: false,
        }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    expect(screen.getByRole('checkbox', { name: t.runtimeSpecEnabled })).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.enabled).toBe(false);
  });

  it('loads a configured spec as stored, never from the parent', async () => {
    const { putSpecs } = renderSection({
      application: { ...application, api_flavors: ['openai'], responses_mode: 'translate' },
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          api_flavors: ['anthropic'],
          responses_mode: 'disabled',
          messages_mode: 'translate',
        }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['anthropic']);
    expect(putSpecs[0].body.responses_mode).toBe('disabled');
    expect(putSpecs[0].body.messages_mode).toBe('translate');
  });
});

// The list stays on screen while an Edit GET is in flight, so the operator can
// click Edit on another row, or Create, before it lands. Only the form the
// operator opened last may be filled: a GET landing late for an earlier click
// would otherwise switch the form to that mapping's spec while the names stay
// the later mapping's, and the save would write the later mapping's upstream
// model name onto the earlier mapping.
describe('RuntimeAdminSection overlapping form opens', () => {
  const specA = makeSpec({
    configured: true,
    id: 'spec_a',
    mapping_id: 'map_a',
    binary: '/opt/a/llama-server',
  });
  const specB = makeSpec({
    configured: true,
    id: 'spec_b',
    mapping_id: 'map_b',
    binary: '/opt/b/llama-server',
  });

  function renderTwoMappings() {
    return renderSection({
      mappings: [
        makeMapping({ id: 'map_a', gateway_model_name: 'gw-a', app_model_name: 'app-a' }),
        makeMapping({ id: 'map_b', gateway_model_name: 'gw-b', app_model_name: 'app-b' }),
      ],
      specsByMappingId: { map_a: specA, map_b: specB },
    });
  }

  // Holds every later spec GET open until the test lands (or fails) it, per
  // mapping.
  function holdSpecGets(fakeApi: ReturnType<typeof renderSection>['fakeApi']) {
    const settlers = new Map<string, (outcome: 'land' | 'fail') => void>();
    fakeApi.runtimeSpec.mockImplementation(
      (mappingId: string) =>
        new Promise<RuntimeSpec>((resolve, reject) => {
          settlers.set(mappingId, (outcome) =>
            outcome === 'land'
              ? resolve(mappingId === 'map_a' ? specA : specB)
              : reject(new Error(`spec GET for ${mappingId} failed`)),
          );
        }),
    );
    const settle = (mappingId: string, outcome: 'land' | 'fail') =>
      act(async () => {
        settlers.get(mappingId)?.(outcome);
        await Promise.resolve();
        await Promise.resolve();
      });
    return {
      land: (mappingId: string) => settle(mappingId, 'land'),
      fail: (mappingId: string) => settle(mappingId, 'fail'),
    };
  }

  async function settleListLoad(fakeApi: ReturnType<typeof renderSection>['fakeApi']) {
    await screen.findByText('gw-b');
    await waitFor(() => expect(fakeApi.runtimeSpec).toHaveBeenCalledTimes(2));
    await act(async () => {
      await Promise.resolve();
    });
  }

  it('keeps the later Edit when the earlier Edit GET lands last', async () => {
    const { fakeApi, putSpecs, updatedMappings } = renderTwoMappings();
    await settleListLoad(fakeApi);
    const { land } = holdSpecGets(fakeApi);

    fireEvent.click(inRowWith('gw-a').getByRole('button', { name: t.runtimeSpecEditAction }));
    fireEvent.click(inRowWith('gw-b').getByRole('button', { name: t.runtimeSpecEditAction }));
    await land('map_b');
    expect(await screen.findByLabelText(t.runtimeSpecBinary)).toHaveValue('/opt/b/llama-server');

    await land('map_a');
    expect(screen.getByLabelText(t.runtimeSpecBinary)).toHaveValue('/opt/b/llama-server');
    expect(screen.getByLabelText(t.mappingGatewayName)).toHaveValue('gw-b');
    expect(screen.getByLabelText(t.mappingAppName)).toHaveValue('app-b');

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].mappingId).toBe('map_b');
    expect(updatedMappings.map((u) => u.id)).toEqual(['map_b']);
  });

  // The earlier GET landing FIRST must not release the later row, whose own
  // GET is still in flight, nor report a failure for a click the operator has
  // already moved on from.
  it('keeps the later row locked, and stays silent, when the earlier Edit GET settles first', async () => {
    const { fakeApi } = renderTwoMappings();
    await settleListLoad(fakeApi);
    const { land, fail } = holdSpecGets(fakeApi);

    fireEvent.click(inRowWith('gw-a').getByRole('button', { name: t.runtimeSpecEditAction }));
    fireEvent.click(inRowWith('gw-b').getByRole('button', { name: t.runtimeSpecEditAction }));
    await fail('map_a');
    expect(screen.queryByText('spec GET for map_a failed')).not.toBeInTheDocument();
    expect(
      inRowWith('gw-b').getByRole('button', { name: t.runtimeSpecEditAction }),
    ).toHaveAttribute('aria-disabled', 'true');
    expect(screen.queryByLabelText(t.runtimeSpecBinary)).not.toBeInTheDocument();

    await land('map_b');
    expect(await screen.findByLabelText(t.runtimeSpecBinary)).toHaveValue('/opt/b/llama-server');
  });

  it('does not let an Edit GET landing after a Create take the form over', async () => {
    const { fakeApi, created } = renderTwoMappings();
    await settleListLoad(fakeApi);
    const { land } = holdSpecGets(fakeApi);

    fireEvent.click(inRowWith('gw-a').getByRole('button', { name: t.runtimeSpecEditAction }));
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });

    await land('map_a');
    expect(screen.getByLabelText(t.mappingAppName)).toHaveValue('app-new');
    expect(screen.getByLabelText(t.runtimeSpecBinary)).toHaveValue('');
    expect(screen.getByRole('button', { name: t.runtimeSpecCreate })).toBeInTheDocument();
    expect(created).toHaveLength(0);

    // The superseded click does not leave its row locked behind it.
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));
    // IconAction marks a disabled action with aria-disabled, not `disabled`.
    await waitFor(() =>
      expect(
        inRowWith('gw-a').getByRole('button', { name: t.runtimeSpecEditAction }),
      ).not.toHaveAttribute('aria-disabled'),
    );
  });
});

describe('RuntimeAdminSection edit + delete', () => {
  it('edits an existing spec', async () => {
    const spec = makeSpec({
      configured: true,
      mapping_id: 'map_1',
      enabled: true,
      binary: '/usr/bin/llama-server',
      args: ['--foo'],
    });
    const { putSpecs, updatedMappings } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
    });

    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));

    const binaryField = await screen.findByLabelText(t.runtimeSpecBinary);
    expect((binaryField as HTMLInputElement).value).toBe('/usr/bin/llama-server');
    fireEvent.change(binaryField, { target: { value: '/usr/bin/llama-server-v2' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].mappingId).toBe('map_1');
    expect(putSpecs[0].body.binary).toBe('/usr/bin/llama-server-v2');
    await waitFor(() => expect(updatedMappings).toHaveLength(1));
    expect(updatedMappings[0].id).toBe('map_1');
  });

  it('deletes a configured spec (not the mapping)', async () => {
    const { deletedSpecIds, deletedMappingIds } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: makeSpec({ configured: true, mapping_id: 'map_1' }) },
    });

    await screen.findByText('gw-model');
    // `findByText` answers for the mappings list, not for this row's lazy spec
    // GET, and awaiting the Delete by NAME does not answer for it either -- the
    // shared label matches the disabled 'unknown' state too, and the click is
    // then swallowed (see `waitForEnabledButton`). Seen in CI as an instant
    // `role "dialog"` failure.
    await waitForEnabledButton(t.runtimeSpecDelete);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecDelete }));
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.runtimeSpecDelete }),
    );

    await waitFor(() => expect(deletedSpecIds).toEqual(['map_1']));
    expect(deletedMappingIds).toHaveLength(0);
  });

  it('deletes the mapping itself when no spec is configured yet', async () => {
    const { deletedSpecIds, deletedMappingIds } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: unconfiguredSpec('map_1') },
    });

    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.mappingDelete }));
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.mappingDelete }),
    );

    await waitFor(() => expect(deletedMappingIds).toEqual(['map_1']));
    expect(deletedSpecIds).toHaveLength(0);
  });

  it('shows the spec stored API-variant values on edit', async () => {
    const spec = makeSpec({
      configured: true,
      mapping_id: 'map_1',
      api_flavors: ['anthropic'],
      responses_mode: 'disabled',
      messages_mode: 'passthrough',
    });
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
    });

    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));

    expect(await screen.findByLabelText(t.runtimeSpecBinary)).toBeInTheDocument();
    expect(screen.getByRole('checkbox', { name: 'anthropic' })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'openai' })).not.toBeChecked();
    expect(screen.getByRole('combobox', { name: t.applicationMessagesMode })).toHaveTextContent(
      t.applicationModePassthrough,
    );
  });

  it('shows a stored spec openai_images as ticked, and unticking it removes it from the PUT', async () => {
    const spec = makeSpec({
      configured: true,
      mapping_id: 'map_1',
      binary: '/opt/sd-server/sd-server',
      api_flavors: ['openai', 'openai_images'],
    });
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
    });

    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    const images = await screen.findByRole('checkbox', { name: t.applicationFlavorOpenaiImages });
    expect(images).toBeChecked();

    fireEvent.click(images);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai']);
  });
});

/**
 * A mapping's `images_only` marker is computed from its EFFECTIVE flavors,
 * which are the launch spec's once one exists. The mapping rows this screen
 * holds were read before the spec write, so every write that can change the
 * effective flavors (a create, an edit, a spec delete) re-reads them; the
 * model-mapping tab's edit mask reads the marker off those rows.
 */
describe('RuntimeAdminSection reloads the mappings after a spec write', () => {
  /**
   * Wraps the fake's mappings read, keeping what it answers, so that every
   * later call records how many entries `writes` held when it was issued. A
   * reload issued before the write has committed records 0.
   */
  function recordWritesSeenByMappingReads(
    fakeApi: ReturnType<typeof renderSection>['fakeApi'],
    writes: readonly unknown[],
  ): number[] {
    const original = fakeApi.mappings.getMockImplementation()!;
    const seen: number[] = [];
    fakeApi.mappings.mockImplementation((applicationId: string) => {
      seen.push(writes.length);
      return original(applicationId);
    });
    return seen;
  }

  it('re-reads the marker after a spec edit, so the mapping tab disables the context probe', async () => {
    const { fakeApi, putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          binary: '/opt/sd-server/sd-server',
          api_flavors: ['openai'],
        }),
      },
    });
    await screen.findByText('gw-model');
    // What the gateway answers once the spec names openai_images only -- and
    // only once it does: a read issued before the PUT still sees the old spec.
    fakeApi.mappings.mockImplementation(async () => ({
      data: [makeMapping({ id: 'map_1', images_only: putSpecs.length > 0 })],
    }));

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('checkbox', { name: t.applicationFlavorOpenaiImages }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'openai' }));
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai_images']);
    await waitFor(() => expect(fakeApi.mappings).toHaveBeenCalledTimes(2));

    fireEvent.click(await screen.findByRole('tab', { name: t.runtimeMappingTab }));
    fireEvent.click(await screen.findByRole('button', { name: t.mappingEdit }));
    const probe = await screen.findByRole('button', { name: t.mappingProbeContext });
    await waitFor(() => expect(probe).toBeDisabled());
    expect(probe).toHaveAccessibleDescription(t.mappingProbeContextImagesOnly);
  });

  it('re-reads the mappings after a create has written the spec', async () => {
    const { fakeApi, putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    const writesSeen = recordWritesSeenByMappingReads(fakeApi, putSpecs);
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    await waitFor(() => expect(fakeApi.mappings).toHaveBeenCalledTimes(2));
    expect(writesSeen).toEqual([1]);
  });

  // The warnings are the other thing a spec write can change, and they are
  // re-read together with the mappings.
  it('re-reads the warnings along with the mappings after a spec write', async () => {
    const { fakeApi, putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    await waitFor(() => expect(fakeApi.runtimeWarnings).toHaveBeenCalledTimes(2));
  });

  it('re-reads the mappings after a spec delete, which returns the mapping to the application flavors', async () => {
    const { fakeApi, deletedSpecIds } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: makeSpec({ configured: true, mapping_id: 'map_1' }) },
    });
    await screen.findByText('gw-model');
    await waitForEnabledButton(t.runtimeSpecDelete);
    const writesSeen = recordWritesSeenByMappingReads(fakeApi, deletedSpecIds);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecDelete }));
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.runtimeSpecDelete }),
    );

    await waitFor(() => expect(deletedSpecIds).toEqual(['map_1']));
    await waitFor(() => expect(fakeApi.mappings).toHaveBeenCalledTimes(2));
    expect(writesSeen).toEqual([1]);
  });
});

describe('RuntimeAdminSection GPU-row ordering', () => {
  it('reorders GPU rows (move down) and sends the new gpus order in the PUT', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          id: 'spec_1',
          mapping_id: 'map_1',
          // `binary` is HTML5-`required` on this form (RuntimeAdminSection.tsx
          // :3419) regardless of GPU config, so it must be non-blank for the
          // Save click below to actually reach the submit handler.
          binary: '/usr/bin/llama-server',
          gpus: [
            { vendor: '', index: 0, vram_estimate_mb: 1000, vram_measured_mb: 0 },
            { vendor: '', index: 1, vram_estimate_mb: 2000, vram_measured_mb: 0 },
            { vendor: '', index: 2, vram_estimate_mb: 3000, vram_measured_mb: 0 },
          ],
        }),
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    // Move the first GPU row down one slot: 0,1,2 -> 1,0,2
    fireEvent.click(await screen.findByRole('button', { name: `${t.modelGroupMoveDown}: GPU 0` }));
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.gpus.map((g) => g.index)).toEqual([1, 0, 2]);
  });
});

// Review round 2, Important 1/2/3: the agent's ExpandPlaceholders classifies
// ${...} occurrences in BOTH args and env values with the exact same rule
// (server-agent/internal/runtime/policy_local.go); the portal form has to
// match it precisely -- neither stricter (would block a legitimate model-
// server templating token) nor looser (would let a spec save that can never
// start). These tests pin both directions, in both fields.
describe('RuntimeAdminSection placeholder validation (mirrors the agent policy)', () => {
  async function openCreateAndFillBase() {
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
  }

  it('accepts ${PORT} and ${AGENT_ENV:NAME} exactly, in args and env alike', async () => {
    const { putSpecs } = renderSection();
    await openCreateAndFillBase();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '--port\n${PORT}' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
      target: { value: 'TOKEN=${AGENT_ENV:MY_TOKEN}' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.args).toEqual(['--port', '${PORT}']);
    expect(putSpecs[0].body.env).toEqual({ TOKEN: '${AGENT_ENV:MY_TOKEN}' });
  });

  it('accepts ${TRANSPORT} -- a substring/Contains check would wrongly refuse this', async () => {
    const { created, putSpecs } = renderSection();
    await openCreateAndFillBase();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '--endpoint\n${TRANSPORT}' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(created).toHaveLength(1));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.args).toEqual(['--endpoint', '${TRANSPORT}']);
  });

  it('accepts ${EXPORT_DIR} and ${MY_AGENT_ENVIRONMENT} in env values', async () => {
    const { putSpecs } = renderSection();
    await openCreateAndFillBase();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
      target: { value: 'A=${EXPORT_DIR}\nB=${MY_AGENT_ENVIRONMENT}' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.env).toEqual({ A: '${EXPORT_DIR}', B: '${MY_AGENT_ENVIRONMENT}' });
  });

  it('rejects ${PORTX} in an argument as a malformed near-miss', async () => {
    const { created, putSpecs } = renderSection();
    await openCreateAndFillBase();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '--port\n${PORTX}' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    expect(
      await screen.findByText(t.runtimeSpecPlaceholderInvalid, { exact: false }),
    ).toBeInTheDocument();
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  it('rejects the lowercase ${port} near-miss in an argument', async () => {
    const { created } = renderSection();
    await openCreateAndFillBase();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), { target: { value: '${port}' } });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    expect(
      await screen.findByText(t.runtimeSpecPlaceholderInvalid, { exact: false }),
    ).toBeInTheDocument();
    expect(created).toHaveLength(0);
  });

  it('rejects the empty-name ${AGENT_ENV:} near-miss in an env value', async () => {
    const { created } = renderSection();
    await openCreateAndFillBase();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
      target: { value: 'A=${AGENT_ENV:}' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    expect(
      await screen.findByText(t.runtimeSpecPlaceholderInvalid, { exact: false }),
    ).toBeInTheDocument();
    expect(created).toHaveLength(0);
  });

  it('rejects ${AGENT_ENV:OP_AGENT_*} used in an ARGUMENT, not only in env', async () => {
    const { created, putSpecs } = renderSection();
    await openCreateAndFillBase();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '--token=${AGENT_ENV:OP_AGENT_TOKEN}' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    expect(await screen.findByText(t.runtimeSpecEnvReserved)).toBeInTheDocument();
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });
});

// The arguments field's contract -- ONE argument per line, a flag and its
// value on two lines -- used to be stated nowhere at all: its label read
// "Arguments" and nothing else. An operator pasted a whole llama-server
// command line onto one line, the parser (correctly) made that one argv
// element, and the first explanation they got was llama-server's own
// `error: invalid argument: --port 50395 --mmproj C:\... -m C:\... --temp 1.0`
// -- a foreign program's rejection that cannot possibly explain OUR rule.
//
// These tests pin the three signals that replace that experience, and, just as
// importantly, pin what they must NOT fire on: the detection separates "looks
// like a whole command line" from "contains a space", and only the first is
// safe to act on, because a legitimate argument value contains spaces all the
// time (a Windows path, a chat template, a prompt fragment).
describe('RuntimeAdminSection arguments field contract (hint + warnings)', () => {
  async function openCreateForm() {
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
  }

  function setArgs(value: string) {
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), { target: { value } });
  }

  // The example is multi-line by nature, and testing-library's default
  // normalizer collapses whitespace -- which would erase exactly the property
  // under test. Compare the text node verbatim instead.
  const verbatim = { normalizer: (s: string) => s };

  it('states the one-token-per-line rule under the field and SHOWS it as an example', async () => {
    renderSection();
    await openCreateForm();

    expect(screen.getByText(t.runtimeSpecArgsHint)).toBeInTheDocument();
    // The example is the load-bearing half: a flag and its value on separate
    // lines, ${PORT} rather than a number, and a path whose internal spaces do
    // NOT split it.
    const example = screen.getByText(t.runtimeSpecArgsExample, verbatim);
    expect(example).toBeInTheDocument();
    expect(example.textContent).toBe(
      '--port\n${PORT}\n-m\nC:\\Program Files\\models\\Qwen3-27B-Q4.gguf',
    );
  });

  it('warns when a whole command line is pasted onto one line, naming the line', async () => {
    renderSection();
    await openCreateForm();
    setArgs(
      '--port 50395 --mmproj C:\\models\\mmproj-BF16.gguf -m C:\\models\\Qwen3.8-27B-UD-Q4-K-XL.gguf --temp 1.0',
    );

    const warning = await screen.findByText(t.runtimeSpecArgsCommandLine, { exact: false });
    expect(warning.textContent).toContain('--port 50395 --mmproj');
  });

  it('warns rather than refuses: the pasted line still saves if the operator insists', async () => {
    const { created, putSpecs } = renderSection();
    await openCreateForm();
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    setArgs('--port 50395 --mmproj C:\\models\\mmproj-BF16.gguf');
    expect(
      await screen.findByText(t.runtimeSpecArgsCommandLine, { exact: false }),
    ).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(created).toHaveLength(1);
    expect(putSpecs[0].body.args).toEqual(['--port 50395 --mmproj C:\\models\\mmproj-BF16.gguf']);
  });

  it('does NOT warn about a Windows model path whose spaces are part of the value', async () => {
    renderSection();
    await openCreateForm();
    setArgs('-m\nC:\\Program Files\\models\\Qwen3 27B UD-Q4-K-XL.gguf');

    expect(screen.queryByText(t.runtimeSpecArgsCommandLine, { exact: false })).toBeNull();
  });

  it('does NOT warn about a chat template full of dash-prefixed tokens', async () => {
    renderSection();
    await openCreateForm();
    // Jinja whitespace-control markers: `-%}` twice over, plus a leading `{%-`.
    // A naive "more than one token starting with a dash" rule fires on this;
    // requiring a LETTER after the dashes is what keeps it off correct input.
    setArgs('--chat-template\n{%- for m in messages -%}{{ m.content }}{%- endfor -%}');

    expect(screen.queryByText(t.runtimeSpecArgsCommandLine, { exact: false })).toBeNull();
  });

  it('warns about a hard-coded --port while the agent is the one assigning it', async () => {
    renderSection();
    await openCreateForm();
    setArgs('--port\n50395');

    const warning = await screen.findByText(t.runtimeSpecArgsHardcodedPort, { exact: false });
    expect(warning.textContent).toContain('50395');
  });

  // The flag and its value squeezed onto one line, in every separator the
  // pattern accepts -- "=", "=" padded with spaces, and plain whitespace.
  it.each([
    '--port=50395',
    '--port 50395',
    '--port = 50395',
    '--listen-port=7860',
    '--listen-port 7860',
  ])('warns about a hard-coded port written inline as %s', async (arg) => {
    renderSection();
    await openCreateForm();
    setArgs(arg);

    const warning = await screen.findByText(t.runtimeSpecArgsHardcodedPort, { exact: false });
    expect(warning.textContent).toContain(arg.replace(/\D+/g, ' ').trim().split(' ').pop());
  });

  it('does NOT warn when the port argument is ${PORT}', async () => {
    renderSection();
    await openCreateForm();
    setArgs('--port\n${PORT}');

    expect(screen.queryByText(t.runtimeSpecArgsHardcodedPort, { exact: false })).toBeNull();
  });

  // sd-server's listen flag is --listen-port, not
  // --port (it has no bare --port at all) -- the very flag this type's own
  // argument example teaches. Missing it here would mean a hardcoded
  // "--listen-port 7860" gets no warning, and the result is the same
  // health-check-fails-forever kill this whole feature exists to prevent.
  it("warns about a hard-coded --listen-port (sd-server's own listen flag)", async () => {
    renderSection();
    await openCreateForm();
    setArgs('--listen-port\n7860');

    const warning = await screen.findByText(t.runtimeSpecArgsHardcodedPort, { exact: false });
    expect(warning.textContent).toContain('7860');
  });

  it('does NOT warn when --listen-port is ${PORT}', async () => {
    renderSection();
    await openCreateForm();
    setArgs('--listen-port\n${PORT}');

    expect(screen.queryByText(t.runtimeSpecArgsHardcodedPort, { exact: false })).toBeNull();
  });

  it('does NOT warn about literal numbers in unrelated arguments', async () => {
    renderSection();
    await openCreateForm();
    // Every one of these is a bare in-range number: the NUMBER carries no
    // signal, only a port-naming flag in front of it does.
    setArgs('--ctx-size\n32768\n-ngl\n99\n--threads\n8080\n--port\n${PORT}');

    expect(screen.queryByText(t.runtimeSpecArgsHardcodedPort, { exact: false })).toBeNull();
  });

  it('does NOT warn about a literal --port once the listen port is pinned to it', async () => {
    renderSection();
    await openCreateForm();
    setArgs('--port\n50395');
    expect(
      await screen.findByText(t.runtimeSpecArgsHardcodedPort, { exact: false }),
    ).toBeInTheDocument();

    fireEvent.change(screen.getByLabelText(t.runtimeSpecListenPort), {
      target: { value: '50395' },
    });

    expect(screen.queryByText(t.runtimeSpecArgsHardcodedPort, { exact: false })).toBeNull();
  });

  // Round 2, same operator: with the arguments split correctly, the next
  // failure was `error while handling argument "--chat-template-file": error:
  // failed to open file 'C:\llama-swap\chat-template.jinja'` -- a trailing
  // space left behind by the paste, invisible in the field, indistinguishable
  // from a missing file.
  it('makes an invisible trailing space visible, naming the line and marking the space', async () => {
    renderSection();
    await openCreateForm();
    setArgs('--chat-template-file\nC:\\llama-swap\\chat-template.jinja ');

    const warning = await screen.findByText(t.runtimeSpecArgsEdgeWhitespace, { exact: false });
    const detail = screen.getByText('2: C:\\llama-swap\\chat-template.jinja·', verbatim);
    expect(warning).toBeInTheDocument();
    expect(detail).toBeInTheDocument();
  });

  it('flags leading whitespace too, on the line it is actually on', async () => {
    renderSection();
    await openCreateForm();
    setArgs('--alias\n  qwen3-27b');

    expect(
      await screen.findByText(t.runtimeSpecArgsEdgeWhitespace, { exact: false }),
    ).toBeInTheDocument();
    expect(screen.getByText('2: ··qwen3-27b', verbatim)).toBeInTheDocument();
  });

  it('reports a whitespace-only line as its own case, not as an edge-space one', async () => {
    renderSection();
    await openCreateForm();
    setArgs('--alias\n \nqwen3-27b');

    expect(
      await screen.findByText(t.runtimeSpecArgsBlankLine, { exact: false }),
    ).toBeInTheDocument();
    expect(screen.getByText('2: ·', verbatim)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecArgsEdgeWhitespace, { exact: false })).toBeNull();
  });

  it('flags meaningful trailing whitespace but never rewrites or blocks it', async () => {
    const { putSpecs } = renderSection();
    await openCreateForm();
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    // A reverse-prompt whose trailing space is the whole point of the value.
    setArgs('--reverse-prompt\nUser: ');
    expect(
      await screen.findByText(t.runtimeSpecArgsEdgeWhitespace, { exact: false }),
    ).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.args).toEqual(['--reverse-prompt', 'User: ']);
  });

  it('says nothing at all about a correctly written argument list', async () => {
    renderSection();
    await openCreateForm();
    setArgs('--port\n${PORT}\n-m\nC:\\Program Files\\models\\Qwen3 27B.gguf\n--ctx-size\n32768');

    expect(screen.queryByText(t.runtimeSpecArgsCommandLine, { exact: false })).toBeNull();
    expect(screen.queryByText(t.runtimeSpecArgsHardcodedPort, { exact: false })).toBeNull();
    expect(screen.queryByText(t.runtimeSpecArgsEdgeWhitespace, { exact: false })).toBeNull();
    expect(screen.queryByText(t.runtimeSpecArgsBlankLine, { exact: false })).toBeNull();
  });
});

// Review round 2, Important 2/3: a load -> open edit -> save WITHOUT any
// change must be a no-op on the wire. Filtering "blank-looking" arg lines or
// trimming env values would silently rewrite the spec on every untouched
// save -- this pins the fix and would fail against the prior filtering
// behaviour.
describe('RuntimeAdminSection edit-without-changes round trip', () => {
  it('preserves a blank arg line, an indented arg, and trailing whitespace in an env value unchanged', async () => {
    const originalArgs = ['--foo', '', '--bar', '  --indented'];
    const originalEnv = { SOME_VAR: 'value with trailing space   ', OTHER: 'plain' };
    const spec = makeSpec({
      configured: true,
      mapping_id: 'map_1',
      binary: '/usr/bin/llama-server',
      args: originalArgs,
      env: originalEnv,
    });
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
    });

    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    // No edits at all -- just re-save exactly what was loaded.
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.args).toEqual(originalArgs);
    expect(putSpecs[0].body.env).toEqual(originalEnv);
  });
});

// The co-residency tab is the role-grouped editor over real data (see
// CoResidencyEditor.test.tsx for the component's own behaviour). These tests pin
// the SECTION's data flow: every write is the COMPLETE document -- all explicit
// pairs plus the mode, never a delta and never a mode-only update -- the editor
// is not usable until the data it writes from and groups by has settled, and it
// groups by each spec's role, not by the mapping's capabilities.
describe('RuntimeAdminSection co-residency editor wiring', () => {
  function threeMappings() {
    return [
      makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' }),
      makeMapping({ id: 'map_2', gateway_model_name: 'Bravo' }),
      makeMapping({ id: 'map_3', gateway_model_name: 'Charlie' }),
    ];
  }
  // One configured spec per mapping, carrying the backend's derived role.
  function specsWithRoles(roles: Record<string, RuntimeSpec['role']>) {
    return Object.fromEntries(
      Object.entries(roles).map(([mappingId, role]) => [
        mappingId,
        makeSpec({
          configured: true,
          id: `spec_${mappingId}`,
          mapping_id: mappingId,
          binary: '/usr/bin/llama-server',
          role,
        }),
      ]),
    );
  }
  const chatSpecs = () => specsWithRoles({ map_1: 'chat', map_2: 'chat', map_3: 'chat' });

  async function openTab() {
    fireEvent.click(await screen.findByRole('tab', { name: t.runtimeCoresidency }));
  }
  async function pick(name: string) {
    fireEvent.click(await screen.findByRole('option', { name: new RegExp(name) }));
  }
  async function memberControl(name: string) {
    return screen.findByRole('group', { name: t.coresidencyMemberControl(name) });
  }
  async function setVerdict(member: string, label: string) {
    fireEvent.click(within(await memberControl(member)).getByRole('button', { name: label }));
  }

  it('forbidding a pair PUTs the FULL document: the new verdict, every stored explicit pair, and the mode', async () => {
    const { putCoresidencyBodies } = renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
      coresidency: { mode: 'opt_in', pairs: [{ a: 'map_1', b: 'map_2', verdict: 'allow' }] },
    });
    await openTab();
    await pick('Charlie');
    await setVerdict('Alpha', t.coresidencyVerdictForbid);

    await waitFor(() => expect(putCoresidencyBodies).toHaveLength(1));
    // The pre-existing allow survives AND the forbid is added, in canonical
    // order, under the stored mode -- a delta-only (buggy) implementation would
    // send just the forbid.
    expect(putCoresidencyBodies[0].mode).toBe('opt_in');
    expect(putCoresidencyBodies[0].pairs).toHaveLength(2);
    expect(putCoresidencyBodies[0].pairs).toEqual(
      expect.arrayContaining([
        { a: 'map_1', b: 'map_2', verdict: 'allow' },
        { a: 'map_1', b: 'map_3', verdict: 'forbid' },
      ]),
    );
  });

  it('CRITICAL: switching the mode PUTs the new mode WITH every explicit pair, never a mode-only document', async () => {
    const stored: CoResidency = {
      mode: 'opt_out',
      pairs: [
        { a: 'map_1', b: 'map_2', verdict: 'forbid' },
        { a: 'map_2', b: 'map_3', verdict: 'allow' },
      ],
    };
    const { putCoresidencyBodies } = renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
      coresidency: stored,
    });
    await openTab();
    fireEvent.click(await screen.findByRole('button', { name: t.coresidencyModeOptIn }));

    await waitFor(() => expect(putCoresidencyBodies).toHaveLength(1));
    // The PUT is a full replacement: a body without the pairs would erase every
    // explicit verdict the operator ever set.
    expect(putCoresidencyBodies[0]).toEqual({ mode: 'opt_in', pairs: stored.pairs });
  });

  it("groups each model by its spec's ROLE, not by the mapping's capabilities", async () => {
    // Alpha's mapping says vision + image, which would file it under image/chat
    // by capability. Its spec's derived role is asr, and the role is what groups.
    const mappings = [
      makeMapping({
        id: 'map_1',
        gateway_model_name: 'Alpha',
        vision_capable: true,
        capabilities: [
          { capability: 'image', verdict: 'yes', source: 'manual', checked_at: '' },
          { capability: 'vision', verdict: 'yes', source: 'manual', checked_at: '' },
        ],
      }),
      makeMapping({ id: 'map_2', gateway_model_name: 'Bravo' }),
      makeMapping({ id: 'map_3', gateway_model_name: 'Charlie' }),
    ];
    renderSection({
      mappings,
      specsByMappingId: specsWithRoles({ map_1: 'asr', map_2: 'chat', map_3: 'embedding' }),
    });
    await openTab();
    await pick('Bravo');

    expect(
      within(await screen.findByRole('region', { name: t.coresidencyRoleAsr })).getByRole('group', {
        name: t.coresidencyMemberControl('Alpha'),
      }),
    ).toBeInTheDocument();
    expect(
      within(screen.getByRole('region', { name: t.coresidencyRoleEmbedding })).getByRole('group', {
        name: t.coresidencyMemberControl('Charlie'),
      }),
    ).toBeInTheDocument();
    expect(screen.queryByRole('region', { name: t.coresidencyRoleImage })).toBeNull();
    expect(screen.queryByRole('region', { name: t.coresidencyRoleChat })).toBeNull();
  });

  // The role is derived server-side, and the per-mapping spec cache is filled
  // once per mount. Marking a model embedding on the mapping tab (the main way a
  // model acquires that role) changes its role without touching the cache, so an
  // editor that grouped by the cache would keep filing it under chat until the
  // page was reloaded -- and a chat bulk-set would then hit it. The editor reads
  // each spec's role again every time it is shown.
  it('IMPORTANT: a capability edit on the mapping tab moves the model to its new group', async () => {
    const { updatedMappings } = renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
      roleAfterMappingUpdate: { map_1: 'embedding' },
    });
    await openTab();
    await pick('Bravo');
    // Cached and shown as chat to begin with.
    expect(
      within(await screen.findByRole('region', { name: t.coresidencyRoleChat })).getByRole(
        'group',
        {
          name: t.coresidencyMemberControl('Alpha'),
        },
      ),
    ).toBeInTheDocument();

    // Mark Alpha as an embedding model on the mapping tab.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    const alphaRow = (await screen.findByText('Alpha')).closest('tr') as HTMLElement;
    fireEvent.click(within(alphaRow).getByRole('button', { name: t.mappingEdit }));
    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.mappingEmbeddingCapable }));
    fireEvent.click(await screen.findByRole('option', { name: t.mappingCapabilityYes }));
    fireEvent.click(screen.getByRole('button', { name: t.mappingSave }));
    await waitFor(() => expect(updatedMappings).toHaveLength(1));
    expect(updatedMappings[0].body.capability_verdicts).toEqual({ embedding: 'yes' });

    await openTab();
    await pick('Bravo');
    expect(
      within(await screen.findByRole('region', { name: t.coresidencyRoleEmbedding })).getByRole(
        'group',
        { name: t.coresidencyMemberControl('Alpha') },
      ),
    ).toBeInTheDocument();
    // Out of chat: only Charlie is left there.
    const chat = screen.getByRole('region', { name: t.coresidencyRoleChat });
    expect(
      within(chat).queryByRole('group', { name: t.coresidencyMemberControl('Alpha') }),
    ).toBeNull();
    expect(
      within(chat).getByRole('group', { name: t.coresidencyMemberControl('Charlie') }),
    ).toBeInTheDocument();
  });

  // Deleting a spec leaves a mapping with verdicts and no spec, whose role the
  // backend still derives (from the synthesized document's type and those
  // verdicts). The cache used to be rewritten with a locally built empty
  // document whose role was a hard-coded "other".
  it('IMPORTANT: a deleted spec lands in the group its verdicts give the mapping, not in "other"', async () => {
    const { deletedSpecIds } = renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
      roleAfterSpecDelete: { map_1: 'asr' },
    });
    await screen.findByText('Alpha');
    const alphaRow = screen.getByText('Alpha').closest('tr') as HTMLElement;
    await waitFor(() =>
      expect(within(alphaRow).getByRole('button', { name: t.runtimeSpecDelete })).toBeEnabled(),
    );
    fireEvent.click(within(alphaRow).getByRole('button', { name: t.runtimeSpecDelete }));
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.runtimeSpecDelete }),
    );
    await waitFor(() => expect(deletedSpecIds).toEqual(['map_1']));

    await openTab();
    await pick('Bravo');
    expect(
      within(await screen.findByRole('region', { name: t.coresidencyRoleAsr })).getByRole('group', {
        name: t.coresidencyMemberControl('Alpha'),
      }),
    ).toBeInTheDocument();
    expect(screen.queryByRole('region', { name: t.coresidencyRoleOther })).toBeNull();
  });

  it('re-reads every spec each time the editor is shown, not only once per mount', async () => {
    const { fakeApi } = renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
    });
    await openTab();
    await pick('Bravo');
    await screen.findByRole('region', { name: t.coresidencyRoleChat });
    const afterFirst = fakeApi.runtimeSpec.mock.calls.length;
    // Once for the lazy fan-out and once for the editor's own read, three each.
    expect(afterFirst).toBeGreaterThanOrEqual(6);

    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLimits }));
    await openTab();
    await screen.findByRole('option', { name: /Alpha/ });
    expect(fakeApi.runtimeSpec.mock.calls).toHaveLength(afterFirst + 3);
  });

  it('a language switch re-GETs the mapping list but does not re-read every spec', async () => {
    const { fakeApi, rerenderWithLocale } = renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
    });
    await openTab();
    await screen.findByRole('option', { name: /Alpha/ });
    const specReads = fakeApi.runtimeSpec.mock.calls.length;
    const mappingReads = fakeApi.mappings.mock.calls.length;

    rerenderWithLocale(messages.en);
    await waitFor(() => expect(fakeApi.mappings.mock.calls.length).toBeGreaterThan(mappingReads));

    // Same mappings, so the roles already read are still the roles of this
    // entry: the editor stays up and no spec is fetched again.
    expect(await screen.findByRole('option', { name: /Alpha/ })).toBeInTheDocument();
    expect(fakeApi.runtimeSpec.mock.calls).toHaveLength(specReads);
  });

  it('files a mapping whose spec GET failed under the "other" group', async () => {
    renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
      specFailingIds: ['map_3'],
    });
    await openTab();

    const other = await screen.findByRole('region', { name: t.coresidencyRoleOther });
    expect(
      within(other).getByRole('group', { name: t.coresidencyMemberControl('Charlie') }),
    ).toBeInTheDocument();
    // The two that loaded keep their role.
    expect(
      within(screen.getByRole('region', { name: t.coresidencyRoleChat })).getByRole('group', {
        name: t.coresidencyMemberControl('Bravo'),
      }),
    ).toBeInTheDocument();
  });

  it('does not claim to be loading when the mappings GET failed for good', async () => {
    const { fakeApi } = renderSection({ mappingsFailing: true });
    await openTab();

    // The screen-wide banner and this tab both name it; neither says "loading".
    expect(await screen.findAllByText(t.runtimeMappingsUnavailable)).toHaveLength(2);
    expect(screen.queryByText(t.loading)).not.toBeInTheDocument();
    expect(screen.queryByRole('option')).not.toBeInTheDocument();
    expect(fakeApi.putRuntimeCoresidency).not.toHaveBeenCalled();
  });

  // The grouping reads data that arrives one GET per mapping. Rendered before
  // they have all settled, a model whose spec is still in flight would sit in
  // the wrong group, and a group bulk-set would then write verdicts for the
  // wrong set of models. Nothing is offered until the fan-out is over.
  it('IMPORTANT: shows a loading state and offers no control while a spec GET is still pending', async () => {
    const { fakeApi } = renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
      specPendingIds: ['map_3'],
    });
    await openTab();

    await screen.findByText(t.loading);
    expect(screen.queryByRole('option')).toBeNull();
    expect(screen.queryByRole('button', { name: t.coresidencyModeOptIn })).toBeNull();
    expect(fakeApi.putRuntimeCoresidency).not.toHaveBeenCalled();
  });

  // Review round 1, CRITICAL (carried over): "GET still loading" and "GET
  // resolved to genuinely empty" must not look alike. An editor that rendered
  // from a collapsed empty document before the real GET settled would PUT a full
  // replacement containing ONLY the just-edited pair -- silently erasing every
  // pair a previous admin had saved. Nothing is clickable until the GET settled.
  it('CRITICAL: shows a loading state and performs no write while the co-residency GET is still pending', async () => {
    const { fakeApi } = renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
      coresidencyPending: true,
    });
    await openTab();

    await screen.findByText(t.loading);
    expect(screen.queryByRole('option')).toBeNull();
    expect(screen.queryByRole('group', { name: t.coresidencyMemberControl('Bravo') })).toBeNull();
    expect(fakeApi.putRuntimeCoresidency).not.toHaveBeenCalled();
  });

  // Review round 1, Important (carried over): two edits in quick succession must
  // not let a slow first response overwrite state a second edit already
  // advanced. The editor is disabled while a PUT is outstanding, so a second
  // edit physically cannot fire until the first has been reconciled -- and it
  // says why it is disabled.
  it('IMPORTANT: disables the editor while a PUT is in flight, so a second edit cannot race a still-pending response', async () => {
    let resolveFirst: (v: CoResidency) => void = () => {};
    const firstPut = new Promise<CoResidency>((resolve) => {
      resolveFirst = resolve;
    });
    const { fakeApi, putCoresidencyBodies } = renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
    });
    fakeApi.putRuntimeCoresidency.mockImplementationOnce(async () => firstPut);
    await openTab();
    await setVerdict('Bravo', t.coresidencyVerdictForbid);

    const second = within(await memberControl('Charlie')).getByRole('button', {
      name: t.coresidencyVerdictForbid,
    });
    await waitFor(() => expect(second).toBeDisabled());
    fireEvent.click(second); // disabled -- must be a no-op
    expect(fakeApi.putRuntimeCoresidency).toHaveBeenCalledTimes(1);
    expect(screen.getByText(t.coresidencySaving)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.coresidencyModeOptIn })).toBeDisabled();

    resolveFirst({ mode: 'opt_out', pairs: [{ a: 'map_1', b: 'map_2', verdict: 'forbid' }] });
    await waitFor(() => expect(second).not.toBeDisabled());
    // ...and the reason goes away with it: a live editor must not claim it is saving.
    expect(screen.queryByText(t.coresidencySaving)).toBeNull();

    fireEvent.click(second);
    await waitFor(() => expect(fakeApi.putRuntimeCoresidency).toHaveBeenCalledTimes(2));
    // Only the second call reaches the default (pushing) mock -- the first was
    // overridden above -- so exactly one entry is expected, and it must carry
    // BOTH the reconciled first pair and the new one.
    expect(putCoresidencyBodies).toHaveLength(1);
    expect(putCoresidencyBodies[0].pairs).toHaveLength(2);
    expect(putCoresidencyBodies[0].pairs).toEqual(
      expect.arrayContaining([
        { a: 'map_1', b: 'map_2', verdict: 'forbid' },
        { a: 'map_1', b: 'map_3', verdict: 'forbid' },
      ]),
    );
  });

  it("rolls a rejected save back to the stored document and names the mode error in the operator's language", async () => {
    const { fakeApi } = renderSection({
      mappings: threeMappings(),
      specsByMappingId: chatSpecs(),
      coresidency: { mode: 'opt_out', pairs: [] },
    });
    fakeApi.putRuntimeCoresidency.mockRejectedValueOnce(
      new PortalApiError(400, 'runtime_coresidency.mode_invalid', 'co-residency mode is invalid'),
    );
    await openTab();
    fireEvent.click(await screen.findByRole('button', { name: t.coresidencyModeOptIn }));

    expect(
      await screen.findByText(
        `runtime_coresidency.mode_invalid: ${t.errorRuntimeCoresidencyModeInvalid}`,
      ),
    ).toBeInTheDocument();
    // Back on the stored mode, and live again (not stuck disabled).
    await waitFor(() =>
      expect(screen.getByRole('button', { name: t.coresidencyModeOptOut })).toHaveAttribute(
        'aria-pressed',
        'true',
      ),
    );
    expect(screen.getByRole('button', { name: t.coresidencyModeOptIn })).toBeEnabled();
  });
});

// Task 21: "server limits" -- GPU budget rows prefilled from live telemetry,
// the never-blocking UUID-drift warning, and saving budgets + the process
// limit together.
describe('RuntimeAdminSection server limits wiring', () => {
  // Review round 1, CRITICAL: `budgetRows` starts `[]` and is only ever
  // re-seeded once the GET resolves. If Save were reachable before that,
  // `budgetRows` (still `[]`) would PUT as the full replacement -- erasing
  // every previously configured per-GPU budget on a single premature click.
  // The fix is to render nothing (no Save button, no fields) until the
  // fetch has actually resolved.
  it('CRITICAL: shows a loading state and performs no write while the GPU-budgets GET is still pending', async () => {
    const { fakeApi } = renderSection({ gpuBudgetsPending: true });

    fireEvent.click(await screen.findByText(t.runtimeLimits));

    await screen.findByText(t.loading);
    // Neither the Save button nor the process-limit field exist yet -- there
    // is no way to trigger a write.
    expect(screen.queryByRole('button', { name: t.save })).not.toBeInTheDocument();
    expect(screen.queryByLabelText(t.runtimeMaxProcesses)).not.toBeInTheDocument();
    expect(fakeApi.putGpuBudgets).not.toHaveBeenCalled();
    expect(fakeApi.updateServer).not.toHaveBeenCalled();
  });

  it("prefills a new budget row's index and VRAM (in MB) from live telemetry", async () => {
    renderSection({
      hardware: makeHardware([
        {
          index: 0,
          name: 'RTX 4090',
          uuid: 'GPU-aaa',
          memory_total_bytes: 24 * 1024 * 1024 * 1024,
        },
      ]),
    });

    fireEvent.click(await screen.findByText(t.runtimeLimits));
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecGpuAdd }));

    const indexField = await screen.findByLabelText(t.runtimeSpecGpuIndex);
    expect((indexField as HTMLInputElement).value).toBe('0');
    const budgetField = screen.getByLabelText(t.runtimeGpuBudget);
    expect((budgetField as HTMLInputElement).value).toBe('24576'); // 24 GiB, in MB
  });

  it('renders a UUID-drift warning without disabling any control on that row', async () => {
    renderSection({
      hardware: makeHardware([
        { index: 0, name: 'RTX 5090', uuid: 'GPU-live', memory_total_bytes: 0 },
      ]),
      gpuBudgets: [
        {
          vendor: '',
          index: 0,
          budget_mb: 24000,
          expected_uuid: 'GPU-old',
          expected_name: 'RTX 4090',
        },
      ],
    });

    fireEvent.click(await screen.findByText(t.runtimeLimits));
    const warningIcon = await screen.findByRole('button', {
      name: `${t.runtimeGpuDriftIconLabel}: GPU 0`,
    });
    expect(warningIcon).not.toBeDisabled();
    expect(screen.getByLabelText(t.runtimeSpecGpuIndex)).not.toBeDisabled();
    expect(screen.getByLabelText(t.runtimeGpuBudget)).not.toBeDisabled();
  });

  it('shows no drift warning when the GPU reports no UUID, even if expected_name differs (AMD/Apple -- no drift detection available, not "drift detected")', async () => {
    renderSection({
      // Live name deliberately differs from the stored expected_name -- the
      // drift check compares ONLY the UUID (per the brief); a name mismatch
      // alone must never trigger a warning when no UUID is available on
      // either side.
      hardware: makeHardware([{ index: 0, name: 'Apple M3 Max GPU', memory_total_bytes: 0 }]),
      gpuBudgets: [
        {
          vendor: '',
          index: 0,
          budget_mb: 10000,
          expected_uuid: '',
          expected_name: 'Apple M2 Max GPU',
        },
      ],
    });

    fireEvent.click(await screen.findByText(t.runtimeLimits));
    await screen.findByLabelText(t.runtimeGpuBudget);
    expect(
      screen.queryByRole('button', { name: `${t.runtimeGpuDriftIconLabel}: GPU 0` }),
    ).not.toBeInTheDocument();
  });

  it('saves the GPU budgets and the process limit together', async () => {
    const { putBudgets, updatedServers } = renderSection({
      gpuBudgets: [
        { vendor: '', index: 0, budget_mb: 40000, expected_uuid: '', expected_name: '' },
      ],
      runtimeMaxProcesses: 2,
    });

    fireEvent.click(await screen.findByText(t.runtimeLimits));
    const maxProcField = await screen.findByLabelText(t.runtimeMaxProcesses);
    expect((maxProcField as HTMLInputElement).value).toBe('2');
    fireEvent.change(maxProcField, { target: { value: '5' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(putBudgets).toHaveLength(1));
    expect(putBudgets[0]).toEqual([
      { vendor: '', index: 0, budget_mb: 40000, expected_uuid: '', expected_name: '' },
    ]);
    await waitFor(() => expect(updatedServers).toHaveLength(1));
    expect(updatedServers[0].body.runtime_max_processes).toBe(5);
  });
});

// ---------------------------------------------------------------------------
// Task 22: live status, admin overrides, the restart sequence, file mode and
// the feature-mismatch banner.
// ---------------------------------------------------------------------------

// A fully populated, deliberately NON-default spec: every field carries a
// value that a synthesized/defaulted PUT body would get wrong. Used by the
// override tests, which compare the PUT body field by field.
function fullSpec(overrides: Partial<RuntimeSpec> = {}): RuntimeSpec {
  return makeSpec({
    configured: true,
    id: 'spec_1',
    mapping_id: 'map_1',
    enabled: true,
    binary: '/usr/local/bin/llama-server',
    args: ['--model', '/models/a model.gguf', '--port', '${PORT}'],
    // NOT one of the visibility variables set_visible_devices owns: this
    // fixture also sets that option below, and the two together are exactly
    // the combination the form refuses (validateVisibleDevices) -- a fixture
    // that cannot be saved would make every save-path test below untestable
    // for the wrong reason.
    env: { NCCL_P2P_DISABLE: '1', HF_HOME: '/data/hf' },
    work_dir: '/opt/models',
    listen_port: 8099,
    health_path: '/healthz',
    health_timeout_seconds: 7,
    startup_timeout_seconds: 300,
    idle_timeout_seconds: 600,
    admission_wait_timeout_seconds: 45,
    pinned: true,
    admin_state: '',
    // Non-default on purpose: the override actions build their PUT body by
    // spreading the LOADED spec, so a `false` here could not tell a preserved
    // value from a defaulted one.
    set_visible_devices: true,
    gpus: [{ vendor: '', index: 1, vram_estimate_mb: 22000, vram_measured_mb: 21500 }],
    // Non-default on purpose, both of them: a body that silently dropped the
    // estimate would clear it on an override click, and one that echoed the
    // measurement back would hand an agent-owned number to the PUT.
    ram_estimate_mb: 4096,
    ram_measured_mb: 3000,
    ...overrides,
  });
}

// The PUT body the override actions MUST send: the loaded spec verbatim,
// minus the three server-owned fields, with only admin_state replaced.
function expectedBody(spec: RuntimeSpec, adminState: string): PutRuntimeSpecRequest {
  return {
    enabled: spec.enabled,
    binary: spec.binary,
    args: spec.args,
    env: spec.env,
    work_dir: spec.work_dir,
    listen_port: spec.listen_port,
    health_path: spec.health_path,
    health_timeout_seconds: spec.health_timeout_seconds,
    startup_timeout_seconds: spec.startup_timeout_seconds,
    idle_timeout_seconds: spec.idle_timeout_seconds,
    admission_wait_timeout_seconds: spec.admission_wait_timeout_seconds,
    pinned: spec.pinned,
    admin_state: adminState,
    set_visible_devices: spec.set_visible_devices,
    visible_devices_mode: spec.visible_devices_mode,
    // The execution mode rides the override PUT verbatim: an absent one would
    // reset a wsl spec to native on a Start/Stop/Pin click.
    execution_mode: spec.execution_mode,
    wsl_distro: spec.wsl_distro,
    process_tree: spec.process_tree,
    api_token_mode: spec.api_token_mode,
    api_token_header_source: spec.api_token_header_source,
    api_token_header: spec.api_token_header,
    gpus: spec.gpus,
    // The estimate is operator-owned and replayed verbatim; ram_measured_mb is
    // agent-owned and deliberately absent from the request shape (toEqual
    // fails if an override click echoes it back).
    ram_estimate_mb: spec.ram_estimate_mb,
    // The four instance settings are operator-owned and replayed verbatim too.
    // Their two read-only neighbours, startup_measured_ms and
    // effective_idle_timeout_seconds, have no request counterpart, so an
    // override click that echoed either back fails this toEqual.
    replicable: spec.replicable,
    min_instances: spec.min_instances,
    max_instances: spec.max_instances,
    instance_parallelism: spec.instance_parallelism,
    api_flavors: spec.api_flavors,
    responses_mode: spec.responses_mode,
    messages_mode: spec.messages_mode,
    // Replayed verbatim like the endpoint modes: a PUT that omitted them would reset them.
    decisions_mode: spec.decisions_mode,
    systemone_mode: spec.systemone_mode,
    type: spec.type,
    metrics_path: spec.metrics_path,
    context_probe_path: spec.context_probe_path,
    // #257: replayed verbatim like every other writable field (it rides the
    // rest-spread). Present only when the loaded spec carries the field: a
    // spec stored through a FORM save carries `[]`, one from an older fixture
    // carries nothing, and the override must restate exactly what it read.
    ...(spec.config_files !== undefined ? { config_files: spec.config_files } : {}),
    // #430: log_files travels the same way as config_files.
    ...(spec.log_files !== undefined ? { log_files: spec.log_files } : {}),
    // The cluster configuration rides the same way: an absent cluster_enabled
    // would clear a head's membership. Its read view never travels back.
    ...Object.fromEntries(
      (
        [
          'device_backend',
          'cluster_enabled',
          'member_mode',
          'cluster_network',
          'rpc_transport',
          'lan_exposure_ack',
          'cluster_members',
        ] as const
      )
        .filter((key) => spec[key] !== undefined)
        .map((key) => [key, spec[key]]),
    ),
  };
}

async function openStatusTab() {
  fireEvent.click(await screen.findByRole('tab', { name: t.runtimeLiveStatus }));
}

/**
 * Scopes queries to the table row carrying `text`. Needed as soon as a test
 * has more than one status row: every row renders the same action labels, so
 * an unscoped `getByRole('button', { name: t.runtimeRestart })` would throw
 * on the multiple match rather than tell us anything about a specific row.
 */
function inRowWith(text: string) {
  const rows = screen.getAllByRole('row').filter((r) => r.textContent?.includes(text));
  if (rows.length !== 1) {
    throw new Error(`expected exactly one table row containing ${text}, found ${rows.length}`);
  }
  return within(rows[0]);
}

// cellForColumn resolves a row's cell by its COLUMN HEADER rather than a
// hard-coded index -- the same precedent as ModelServersSection.test.tsx's
// helper of the same name. Needed for #57: the mapping table's `gpus` column
// already falls back to the shared "—" em-dash when a spec has no GPUs (the
// default `makeSpec()` shape), and the probes column now falls back to the
// SAME glyph when both probes are unreported. A positional or page-wide
// `getByText('—')` assertion could not tell those two cells apart -- it would
// happily pass against the neighbouring `gpus` cell even if the probes column
// were reverted to rendering nothing at all.
function cellForColumn(rowText: string, columnLabel: string): HTMLElement {
  const rows = screen.getAllByRole('row').filter((r) => r.textContent?.includes(rowText));
  if (rows.length !== 1) {
    throw new Error(`expected exactly one table row containing ${rowText}, found ${rows.length}`);
  }
  const row = rows[0];
  const headers = within(row.closest('table')!).getAllByRole('columnheader');
  const index = headers.findIndex((h) => h.textContent?.trim() === columnLabel);
  if (index < 0) throw new Error(`no column header labelled ${columnLabel}`);
  return within(row).getAllByRole('cell')[index];
}

describe('RuntimeAdminSection live status list', () => {
  it('renders one row per reported process with its state, since, pid, port, in-flight and restarts', async () => {
    const { stream } = renderSection({
      statusRows: [
        makeStatus({
          spec_id: 'spec_1',
          model: 'app-model',
          state: 'running',
          pid: 4242,
          port: 8099,
          in_flight: 3,
          restarts: 2,
        }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();

    expect(await screen.findByText('app-model')).toBeInTheDocument();
    expect(screen.getByText(t.runtimeStateRunning)).toHaveAttribute('data-status', 'active');
    expect(screen.getByText('4242')).toBeInTheDocument();
    expect(screen.getByText('8099')).toBeInTheDocument();
    expect(screen.getByText('3')).toBeInTheDocument();
    expect(screen.getByText('2')).toBeInTheDocument();
  });

  // Correction 3: the portal has exactly THREE status colours (success/watch/
  // standby; theme/ThemeRoot.tsx) and statusClassByKey collapses
  // error/disabled/expired onto standby, so a badge map naming 'error' or
  // 'disabled' renders the same grey chip as 'standby'. The colour therefore
  // cannot carry the state; the LABEL has to. This pins both halves: the
  // three colours that DO differ, and nine distinct labels.
  it('uses only the three real colours and lets the label carry every state distinction', async () => {
    const states = [
      'running',
      'starting',
      'pending_vram_unknown',
      'stopped',
      'draining',
      'backoff',
      'crashed',
      'start_failed',
      'not_permitted',
    ];
    const { stream } = renderSection({
      statusRows: states.map((state, i) =>
        makeStatus({ spec_id: `spec_${i}`, model: `m-${state}`, state }),
      ),
    });
    stream.setStatus('open');
    await openStatusTab();

    await screen.findByText('m-running');
    expect(screen.getByText(t.runtimeStateRunning)).toHaveAttribute('data-status', 'active');
    expect(screen.getByText(t.runtimeStateStarting)).toHaveAttribute('data-status', 'watch');
    expect(screen.getByText(t.runtimeStatePendingVram)).toHaveAttribute('data-status', 'watch');
    expect(screen.getByText(t.runtimeStateStopped)).toHaveAttribute('data-status', 'standby');
    expect(screen.getByText(t.runtimeStateDraining)).toHaveAttribute('data-status', 'standby');
    expect(screen.getByText(t.runtimeStateBackoff)).toHaveAttribute('data-status', 'standby');
    expect(screen.getByText(t.runtimeStateCrashed)).toHaveAttribute('data-status', 'standby');
    expect(screen.getByText(t.runtimeStateStartFailed)).toHaveAttribute('data-status', 'standby');
    expect(screen.getByText(t.runtimeStateNotPermitted)).toHaveAttribute('data-status', 'standby');
  });

  it('falls back to the raw wire value for a state this portal build does not know', async () => {
    const { stream } = renderSection({
      statusRows: [makeStatus({ state: 'quantum_superposition' })],
    });
    stream.setStatus('open');
    await openStatusTab();
    expect(await screen.findByText('quantum_superposition')).toBeInTheDocument();
  });

  // Two facts, one view: "nothing is running" and "we cannot see what is
  // running" must not look alike. An implementation that only ever renders
  // the generic list-empty text fails this.
  it('tells "no process reported" apart from "the stream is down"', async () => {
    const { stream } = renderSection();
    stream.setStatus('error');
    await openStatusTab();

    expect(await screen.findByText(t.runtimeStreamError)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeStatusEmpty)).not.toBeInTheDocument();

    stream.setStatus('open');
    expect(await screen.findByText(t.runtimeStatusEmpty)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeStreamError)).not.toBeInTheDocument();
  });

  // THE crux of this task (brief, "The failure signal"): last_error is
  // cleared only by the next SUCCESSFUL start, never by a state change, so a
  // spec can be `stopped` and still carry "last attempt failed". "Last load
  // failed" is therefore not a state, and no state chip can convey it -- it
  // needs its own always-visible affordance. An implementation that shows
  // last_error only for crashed/start_failed rows fails this.
  it('shows the last error on a STOPPED row, because last_error survives state changes', async () => {
    const { stream } = renderSection({
      statusRows: [
        makeStatus({
          state: 'stopped',
          last_error: {
            message: 'CUDA error: out of memory',
            at: '2026-07-15T14:32:00Z',
            exit_code: 1,
            failures: 3,
            stderr_tail: 'ggml_cuda_host_malloc: failed to allocate',
          },
        }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();

    expect(await screen.findByText(t.runtimeStateStopped)).toHaveAttribute(
      'data-status',
      'standby',
    );
    // Visible in the row itself, not hidden behind a hover-only tooltip.
    expect(screen.getByText('CUDA error: out of memory')).toBeInTheDocument();
  });

  // A lifecycle failure with a stable code reads as the code's label, so a
  // cluster failure the agent reports in English still reaches the operator
  // in the portal's language; the raw message stays in the tooltip.
  it('labels a last error that carries a stable code', async () => {
    const { stream } = renderSection({
      statusRows: [
        makeStatus({
          state: 'start_failed',
          last_error: {
            message: 'rpc member 10.0.0.2:50052 unreachable',
            at: '2026-07-15T14:32:00Z',
            exit_code: 1,
            failures: 1,
            code: 'runtime.cluster_member_unreachable',
          },
        }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();

    expect(await screen.findByText(t.errorRuntimeClusterMemberUnreachable)).toBeInTheDocument();
    expect(screen.queryByText('rpc member 10.0.0.2:50052 unreachable')).not.toBeInTheDocument();
  });

  it('shows the raw message of a last error whose code this build does not know', async () => {
    const { stream } = renderSection({
      statusRows: [
        makeStatus({
          state: 'start_failed',
          last_error: {
            message: 'something new went wrong',
            at: '2026-07-15T14:32:00Z',
            exit_code: 1,
            failures: 1,
            code: 'runtime.some_future_code',
          },
        }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();

    expect(await screen.findByText('something new went wrong')).toBeInTheDocument();
  });

  it('replaces the row set on every frame instead of appending', async () => {
    const { stream } = renderSection();
    stream.setStatus('open');
    await openStatusTab();

    stream.push([
      makeStatus({ spec_id: 'spec_1', model: 'model-a' }),
      makeStatus({ spec_id: 'spec_2', model: 'model-b' }),
    ]);
    expect(await screen.findByText('model-a')).toBeInTheDocument();
    expect(screen.getByText('model-b')).toBeInTheDocument();

    stream.push([makeStatus({ spec_id: 'spec_1', model: 'model-a' })]);
    await waitFor(() => expect(screen.queryByText('model-b')).not.toBeInTheDocument());
    expect(screen.getByText('model-a')).toBeInTheDocument();
  });

  it('unsubscribes from the stream on unmount', async () => {
    const { stream, unmount } = renderSection();
    await openStatusTab();
    expect(stream.unsubscribes()).toBe(0);
    unmount();
    expect(stream.unsubscribes()).toBe(1);
  });

  it('joins the live state into the launch-specs list by spec_id', async () => {
    const { stream } = renderSection({
      mappings: [
        makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' }),
        makeMapping({ id: 'map_2', gateway_model_name: 'Bravo' }),
      ],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }),
        map_2: makeSpec({ configured: true, id: 'spec_2', mapping_id: 'map_2' }),
      },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'starting' })],
    });
    stream.setStatus('open');

    // Specs tab is the default one.
    await screen.findByText('Alpha');
    // Alpha's spec is reported starting; Bravo's spec has no live status.
    expect(await screen.findByText(t.runtimeStateStarting)).toBeInTheDocument();
    expect(screen.getByText(t.runtimeStatusUnknown)).toBeInTheDocument();
  });
});

// Task 6 (probe-reachability-and-model-status): the agent's per-model
// metrics/context probes are only useful if an operator who forgot
// llama.cpp's `--metrics` flag can SEE it -- rather than silently reading a
// `0` everywhere. `metrics_probe`/`context_probe` join into this same
// launch-specs list by spec_id, exactly like `state` above.
describe('RuntimeAdminSection probe-reachability column (task 6)', () => {
  function probeLabel(prefix: string, state: string): string {
    return `${prefix} ${state}`;
  }

  it('renders independent metrics/context probe chips -- unreachable is the warning colour, ok is the success one', async () => {
    const { stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }),
      },
      statusRows: [
        makeStatus({ spec_id: 'spec_1', metrics_probe: 'unreachable', context_probe: 'ok' }),
      ],
    });
    stream.setStatus('open');
    await screen.findByText('Alpha');

    const metricsChip = screen.getByText(
      probeLabel(t.runtimeProbeMetricsPrefix, t.runtimeProbeStateUnreachable),
    );
    expect(metricsChip).toHaveAttribute('data-status', 'watch');

    const contextChip = screen.getByText(
      probeLabel(t.runtimeProbeContextPrefix, t.runtimeProbeStateOk),
    );
    expect(contextChip).toHaveAttribute('data-status', 'active');
  });

  // "na" (this runtime type has no such endpoint, e.g. Ollama has no
  // /metrics) must NEVER look like the "unreachable" warning -- an Ollama
  // model would otherwise look broken when it is fine.
  it('renders `na` as the neutral chip, never the warning one', async () => {
    const { stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }),
      },
      statusRows: [makeStatus({ spec_id: 'spec_1', metrics_probe: 'na', context_probe: 'na' })],
    });
    stream.setStatus('open');
    await screen.findByText('Alpha');

    // Awaited: the chips render once the status row arrived, after the mapping
    // row itself; a loaded runner has read them before that.
    const chips = await screen.findAllByText(
      probeLabel(t.runtimeProbeMetricsPrefix, t.runtimeProbeStateNa),
    );
    expect(chips.length).toBeGreaterThan(0);
    for (const chip of [
      ...chips,
      ...screen.getAllByText(probeLabel(t.runtimeProbeContextPrefix, t.runtimeProbeStateNa)),
    ]) {
      expect(chip).toHaveAttribute('data-status', 'standby');
      expect(chip).not.toHaveAttribute('data-status', 'watch');
    }
  });

  // "" means "not reported" (a legacy agent, or a non-running child) -- no
  // chip renders for either probe individually, but #57 decided the CELL
  // itself must still say "present, nothing to report": the shared em-dash,
  // not a blank cell indistinguishable from a column that does not exist.
  it('renders the shared em-dash, not a blank cell, when both probes are unreported ("")', async () => {
    const { stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' })],
      specsByMappingId: {
        // Deliberately the DEFAULT `makeSpec()` shape, i.e. `gpus: []` --
        // which makes the neighbouring `gpus` column ALSO fall back to the
        // shared "—" em-dash (`formatGpus`). An unscoped `getByText('—')`
        // would happily match that cell even if the probes column were
        // reverted to rendering `null`; only a column-scoped query can tell
        // the two apart.
        map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }),
      },
      statusRows: [makeStatus({ spec_id: 'spec_1', metrics_probe: '', context_probe: '' })],
    });
    stream.setStatus('open');
    await screen.findByText('Alpha');

    const row = screen.getAllByRole('row').find((r) => r.textContent?.includes('Alpha'));
    if (!row) throw new Error('expected exactly one row containing Alpha');
    // The row's `state` chip (live_status) is the only StatusChip left; no
    // probe chip renders for either the metrics or the context probe.
    expect(row.querySelectorAll('[data-status]')).toHaveLength(1);
    const probesCell = cellForColumn('Alpha', t.runtimeProbesColumn);
    expect(probesCell).toHaveTextContent('—');
    expect(probesCell.querySelectorAll('[data-status]')).toHaveLength(0);
  });

  // FIX 5 of the final whole-branch review: these tooltips were DEAD. MUI's
  // Tooltip works by cloning its event handlers (and a ref) onto its child,
  // and the shared StatusChip destructures only { status, label } -- it
  // spreads nothing onto the inner Chip and is not forwardRef -- so every
  // tooltip prop handed to it was silently dropped and no hover ever opened
  // anything. Wrapping the chip in a plain <span> (the same Tooltip > span >
  // item shape RowActionsMenu already uses for its disabled menu items) gives
  // the Tooltip an element it can attach to, without touching the shared
  // chip's contract. These two tests hover the chip the way a user does and
  // assert the explanation actually appears -- the only assertion that can
  // see the difference, since the label rendered identically either way.
  it('opens the metrics-probe tooltip on hover', async () => {
    const { stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }),
      },
      statusRows: [
        makeStatus({ spec_id: 'spec_1', metrics_probe: 'unreachable', context_probe: '' }),
      ],
    });
    stream.setStatus('open');
    await screen.findByText('Alpha');

    fireEvent.mouseOver(
      screen.getByText(probeLabel(t.runtimeProbeMetricsPrefix, t.runtimeProbeStateUnreachable)),
    );
    expect(await screen.findByRole('tooltip')).toHaveTextContent(t.runtimeProbeTooltipUnreachable);
  });

  it('opens the context-probe tooltip on hover', async () => {
    const { stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }),
      },
      statusRows: [makeStatus({ spec_id: 'spec_1', metrics_probe: '', context_probe: 'ok' })],
    });
    stream.setStatus('open');
    await screen.findByText('Alpha');

    fireEvent.mouseOver(
      screen.getByText(probeLabel(t.runtimeProbeContextPrefix, t.runtimeProbeStateOk)),
    );
    expect(await screen.findByRole('tooltip')).toHaveTextContent(t.runtimeProbeTooltipOk);
  });

  it('shows the router-mode context probe with its own label and tooltip (issue #55)', async () => {
    const { stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }),
      },
      statusRows: [makeStatus({ spec_id: 'spec_1', metrics_probe: '', context_probe: 'router' })],
    });
    stream.setStatus('open');
    await screen.findByText('Alpha');

    // Router mode is its OWN state, not collapsed onto "unreachable" or the
    // neutral "na": the operator can see why the context is not measured.
    const chip = screen.getByText(
      probeLabel(t.runtimeProbeContextPrefix, t.runtimeProbeStateRouter),
    );
    // Neutral, never a warning -- a router server is a valid shape, not a fault
    // (issue #55). Pin the colour, not just the text, so a flip to `watch` fails.
    expect(chip).toHaveAttribute('data-status', 'standby');
    expect(chip).not.toHaveAttribute('data-status', 'watch');
    fireEvent.mouseOver(chip);
    expect(await screen.findByRole('tooltip')).toHaveTextContent(t.runtimeProbeTooltipRouter);
  });
});

// #57: task 6 (above) shipped the probe chips into the launch-specs table's
// `columns` -- the MAPPING table, by the letter of #50's own design spec ("add
// one compact Probes column to the mapping live-status table"). The operator
// who went looking for probe reachability was on the Live-Status tab
// (`statusColumns`, storageKey="op.runtimeStatus") and found nothing there: a
// different table, answering "what is actually RUNNING" rather than "what is
// CONFIGURED". These are the same three cases as the describe block above,
// replayed against the Live-Status tab, so a regression that drops (or never
// restores) the Live-Status column fails HERE even while the mapping table's
// own copy stays green.
describe('RuntimeAdminSection probe-reachability column on Live-Status (#57)', () => {
  function probeLabel(prefix: string, state: string): string {
    return `${prefix} ${state}`;
  }

  it('renders independent metrics/context probe chips on the Live-Status row -- unreachable is the warning colour, ok is the success one', async () => {
    const { stream } = renderSection({
      statusRows: [
        makeStatus({
          spec_id: 'spec_1',
          model: 'Alpha',
          metrics_probe: 'unreachable',
          context_probe: 'ok',
        }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();
    await screen.findByText('Alpha');

    const cell = cellForColumn('Alpha', t.runtimeProbesColumn);
    const metricsChip = within(cell).getByText(
      probeLabel(t.runtimeProbeMetricsPrefix, t.runtimeProbeStateUnreachable),
    );
    expect(metricsChip).toHaveAttribute('data-status', 'watch');

    const contextChip = within(cell).getByText(
      probeLabel(t.runtimeProbeContextPrefix, t.runtimeProbeStateOk),
    );
    expect(contextChip).toHaveAttribute('data-status', 'active');
  });

  // "na" (this runtime type has no such endpoint, e.g. Ollama has no
  // /metrics) must NEVER look like the "unreachable" warning on this table
  // either -- an Ollama model would otherwise look broken when it is fine.
  it('renders `na` as the neutral chip on the Live-Status row, never the warning one', async () => {
    const { stream } = renderSection({
      statusRows: [
        makeStatus({ spec_id: 'spec_1', model: 'Alpha', metrics_probe: 'na', context_probe: 'na' }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();
    await screen.findByText('Alpha');

    const cell = cellForColumn('Alpha', t.runtimeProbesColumn);
    for (const prefix of [t.runtimeProbeMetricsPrefix, t.runtimeProbeContextPrefix]) {
      const chip = within(cell).getByText(probeLabel(prefix, t.runtimeProbeStateNa));
      expect(chip).toHaveAttribute('data-status', 'standby');
      expect(chip).not.toHaveAttribute('data-status', 'watch');
    }
  });

  // Both "" (not reported -- a legacy agent, a non-running child, or no spec
  // status has arrived yet): the shared em-dash, not a blank cell
  // indistinguishable from a column that does not exist -- the whole reason
  // #57 happened. `since` is seeded non-empty so its OWN "–" (en dash, a
  // visually similar but distinct character) fallback cannot be in play, and
  // the column-scoped query means the `pid`/`port` columns' own "–" fallbacks
  // (also seeded away here) could not satisfy the assertion either way.
  it('renders the shared em-dash, not a blank cell, when both probes are unreported ("") on Live-Status', async () => {
    const { stream } = renderSection({
      statusRows: [
        makeStatus({
          spec_id: 'spec_1',
          model: 'Alpha',
          metrics_probe: '',
          context_probe: '',
          since: '2026-07-16T12:00:00Z',
          pid: 4242,
          port: 8099,
        }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();
    await screen.findByText('Alpha');

    const cell = cellForColumn('Alpha', t.runtimeProbesColumn);
    expect(cell).toHaveTextContent('—');
    expect(cell.querySelectorAll('[data-status]')).toHaveLength(0);
  });
});

describe('RuntimeAdminSection admin overrides', () => {
  // The plan's third full-replace hazard: putRuntimeSpec's body is the ENTIRE
  // spec, so a synthesized or defaulted body silently overwrites the
  // operator's configured command line. Comparing the whole body field by
  // field is the only assertion that can see that; checking admin_state alone
  // cannot.
  it('Pin PUTs the loaded spec verbatim with ONLY admin_state changed', async () => {
    const spec = fullSpec();
    const { putSpecs, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
      statusRows: [makeStatus({ spec_id: 'spec_1' })],
    });
    stream.setStatus('open');
    await openStatusTab();

    fireEvent.click(await screen.findByRole('button', { name: t.runtimePinRunning }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].mappingId).toBe('map_1');
    expect(putSpecs[0].body).toEqual(expectedBody(spec, 'force_running'));
  });

  it('clear-override PUTs the loaded spec verbatim with admin_state emptied', async () => {
    const spec = fullSpec({ admin_state: 'force_stopped' });
    const { putSpecs, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'stopped' })],
    });
    stream.setStatus('open');
    await openStatusTab();

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeClearOverride }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toEqual(expectedBody(spec, ''));
  });

  // An override replays the document its own read returns, as is. For a spec
  // stored with [] and "" (no form save produces one) the first override
  // sends them back unchanged; the backend stores them as both text flavors
  // with passthrough, so the next override reads and replays that.
  it('replays a stored [] and "" as is, then the widened document the PUT stored', async () => {
    const spec = fullSpec({
      api_flavors: [],
      responses_mode: '' as EndpointMode,
      messages_mode: '' as EndpointMode,
    });
    const { putSpecs, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
      statusRows: [makeStatus({ spec_id: 'spec_1' })],
    });
    stream.setStatus('open');
    await openStatusTab();

    await waitForEnabledButton(t.runtimePinRunning);
    fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual([]);
    expect(putSpecs[0].body.responses_mode).toBe('');
    expect(putSpecs[0].body.messages_mode).toBe('');

    // The override actions mark their busy lock with aria-disabled.
    await waitFor(() =>
      expect(screen.getByRole('button', { name: t.runtimeClearOverride })).not.toHaveAttribute(
        'aria-disabled',
      ),
    );
    fireEvent.click(screen.getByRole('button', { name: t.runtimeClearOverride }));
    await waitFor(() => expect(putSpecs).toHaveLength(2));
    expect(putSpecs[1].body.api_flavors).toEqual(['openai', 'anthropic']);
    expect(putSpecs[1].body.responses_mode).toBe('passthrough');
    expect(putSpecs[1].body.messages_mode).toBe('passthrough');
  });

  it('shows the override actions the current admin_state allows, and only those', async () => {
    const { stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec({ admin_state: 'force_stopped' }) },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'stopped' })],
    });
    stream.setStatus('open');
    await openStatusTab();

    expect(await screen.findByRole('button', { name: t.runtimeClearOverride })).toBeInTheDocument();
    // Start stays visible, disabled: the gateway refuses every start while
    // the spec is pinned as stopped.
    expect(screen.getByRole('button', { name: t.runtimeStart })).toHaveAttribute(
      'aria-disabled',
      'true',
    );
    // An override is already set -- there is nothing to pin, and a restart
    // would silently end with a DIFFERENT override than it started with.
    expect(screen.queryByRole('button', { name: t.runtimePinStopped })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimeRestart })).not.toBeInTheDocument();
  });

  // T3, the log view's row action. Two properties, and the second is the one
  // that matters: the action exists on rows that get NO other action at all
  // (file mode, an unresolvable spec, a pre-settled report GET), because
  // reading what a process printed is not a write -- and those are exactly the
  // states an operator can be stuck in with no other way to find out what is
  // happening.
  it('offers the log view on every status row and opens a stream for that row only', async () => {
    const { logs, stream } = renderSection({
      statusRows: [
        makeStatus({ spec_id: 'spec_1', model: 'app-model', state: 'crashed' }),
        makeStatus({ spec_id: 'spec_2', model: 'other-model', state: 'running' }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();
    await screen.findByText('app-model');

    // Nothing is streamed before an operator asks: the subscription IS the
    // request, so merely rendering the tab must not start one.
    expect(logs.subscribedSpecIds).toEqual([]);

    fireEvent.click(inRowWith('app-model').getByRole('button', { name: t.runtimeLogs }));
    expect(logs.subscribedSpecIds).toEqual(['spec_1']);
    expect(await screen.findByText(t.runtimeLogsIntro)).toBeInTheDocument();

    // Closing it is what tells the agent to stop.
    fireEvent.click(screen.getByRole('button', { name: t.captureClose }));
    await waitFor(() => expect(logs.unsubscribes()).toBe(1));
  });

  it('offers the log view in file mode, where no override action exists at all', async () => {
    const { logs, stream } = renderSection({
      report: fileModeReport({ specs: [] }),
      statusRows: [makeStatus({ spec_id: 'spec_1', model: 'app-model' })],
    });
    stream.setStatus('open');
    await openStatusTab();
    await screen.findByText('app-model');

    for (const name of [t.runtimeStart, t.runtimeStop, t.runtimePinRunning, t.runtimeRestart]) {
      expect(screen.queryByRole('button', { name })).not.toBeInTheDocument();
    }
    fireEvent.click(inRowWith('app-model').getByRole('button', { name: t.runtimeLogs }));
    expect(logs.subscribedSpecIds).toEqual(['spec_1']);
  });

  // Brief: "If no loaded spec matches the row's spec_id ... render NO
  // override buttons for that row rather than falling back to a synthesized
  // body." A synthesized body would wipe the operator's command line.
  it('renders no override actions for a row whose spec is not loaded', async () => {
    const { fakeApi, stream } = renderSection({
      mappings: [],
      statusRows: [makeStatus({ spec_id: 'spec_from_nowhere', model: 'orphan' })],
    });
    stream.setStatus('open');
    await openStatusTab();

    expect(await screen.findByText('orphan')).toBeInTheDocument();
    for (const name of [t.runtimeStart, t.runtimeStop, t.runtimePinRunning, t.runtimeRestart]) {
      expect(screen.queryByRole('button', { name })).not.toBeInTheDocument();
    }
    expect(fakeApi.putRuntimeSpec).not.toHaveBeenCalled();
  });

  // Same gating discipline as areas 2/3: until the runtime-report GET has
  // settled we do not know whether this screen is about to become read-only,
  // so nothing writable may be presented.
  it('presents no override actions while the runtime-report GET is still pending', async () => {
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1' })],
      reportPending: true,
    });
    stream.setStatus('open');
    await openStatusTab();

    // Fix round 1: this row IS resolvable to a mapping, so the agent-reported
    // name now renders as the subordinate line ("Reported by the agent:
    // app-model") beneath the gateway name -- hence the substring match. The
    // assertion's point is unchanged: the row renders, its actions do not.
    // The row renders -- only its ACTIONS are withheld. Waiting on the
    // GATEWAY name specifically: the per-mapping spec GETs settle after the
    // first paint, so asserting on the agent-reported name alone can match
    // the pre-resolution node that the resolved re-render then replaces.
    expect(await screen.findByText('gw-model')).toBeInTheDocument();
    expect(screen.getByText('app-model', { exact: false })).toBeInTheDocument();
    for (const name of [t.runtimeStop, t.runtimePinRunning, t.runtimeRestart]) {
      expect(screen.queryByRole('button', { name })).not.toBeInTheDocument();
    }
    expect(fakeApi.putRuntimeSpec).not.toHaveBeenCalled();
  });
});

// Opens the confirm dialog on the specs tab and confirms a spec delete whose
// DELETE stays in flight until the test settles it. A settled delete removes
// the stored spec, as the fake's own DELETE does.
async function deleteSpecHeldOpen(
  fakeApi: ReturnType<typeof renderSection>['fakeApi'],
  deletedSpecIds: string[],
  storedSpecs: Record<string, RuntimeSpec>,
) {
  let settle: (outcome: 'ok' | 'fail') => void = () => {};
  fakeApi.deleteRuntimeSpec.mockImplementationOnce((id: string) => {
    deletedSpecIds.push(id);
    return new Promise<{ ok: boolean }>((resolve, reject) => {
      settle = (outcome) => {
        if (outcome === 'fail') {
          reject(new Error('delete failed'));
          return;
        }
        delete storedSpecs[id];
        resolve({ ok: true });
      };
    });
  });
  fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
  await waitForEnabledButton(t.runtimeSpecDelete);
  fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecDelete }));
  fireEvent.click(
    within(screen.getByRole('dialog')).getByRole('button', { name: t.runtimeSpecDelete }),
  );
  await waitFor(() => expect(deletedSpecIds).toEqual(['map_1']));
  return (outcome: 'ok' | 'fail') =>
    act(async () => {
      settle(outcome);
      await Promise.resolve();
      await Promise.resolve();
    });
}

describe('RuntimeAdminSection restart sequence', () => {
  function setupRestart(rowState = 'running') {
    const spec = fullSpec();
    const handles = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: rowState })],
    });
    handles.stream.setStatus('open');
    return { spec, ...handles };
  }

  it('runs force_stopped -> await stopped -> clear override, preserving every other spec field', async () => {
    const { spec, putSpecs, stream } = setupRestart();
    await openStatusTab();

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toEqual(expectedBody(spec, 'force_stopped'));
    // Visible progress while the sequence waits for the stream.
    expect(await screen.findByText(t.runtimeRestartStopping)).toBeInTheDocument();

    // Still running -> nothing further happens.
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'draining' })]);
    expect(putSpecs).toHaveLength(1);

    // The `stopped` frame is the only signal that force_stopped took effect.
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await waitFor(() => expect(putSpecs).toHaveLength(2));
    expect(putSpecs[1].body).toEqual(expectedBody(spec, ''));
    await waitFor(() =>
      expect(screen.queryByText(t.runtimeRestartStopping)).not.toBeInTheDocument(),
    );
  });

  // The likeliest case in practice, and the one a happy-path-only test leaves
  // unproven: the child never reports `stopped`. The wait MUST be bounded and
  // the clear PUT must NOT be sent (the override is still in effect, and the
  // operator has to decide what to do).
  it('bounds the wait: a wedged child surfaces a timeout and never sends the clear', async () => {
    vi.useFakeTimers();
    try {
      const { putSpecs, stream } = setupRestart();
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
      await act(async () => {
        await Promise.resolve();
      });
      expect(putSpecs).toHaveLength(1);

      // Frames keep arriving; the child just never stops.
      for (let i = 0; i < 5; i++) {
        stream.push([makeStatus({ spec_id: 'spec_1', state: 'draining' })]);
        await act(async () => {
          vi.advanceTimersByTime(1000);
          await Promise.resolve();
        });
      }
      expect(putSpecs).toHaveLength(1);
      expect(screen.queryByText(t.runtimeRestartTimeout)).not.toBeInTheDocument();

      await act(async () => {
        vi.advanceTimersByTime(RESTART_STOP_TIMEOUT_MS);
        await Promise.resolve();
      });

      expect(screen.getByText(t.runtimeRestartTimeout)).toBeInTheDocument();
      // The override was deliberately NOT cleared behind the operator's back.
      expect(putSpecs).toHaveLength(1);
      expect(screen.queryByText(t.runtimeRestartStopping)).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it('abandons the sequence on unmount without a further write', async () => {
    const { putSpecs, stream, unmount } = setupRestart();
    await openStatusTab();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    await screen.findByText(t.runtimeRestartStopping);

    unmount();
    expect(stream.unsubscribes()).toBe(1);
    // The `stopped` frame arrives after the component is gone: no clear PUT,
    // and no state update on an unmounted tree.
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await act(async () => {
      await Promise.resolve();
    });
    expect(putSpecs).toHaveLength(1);
  });

  it('abandons the sequence when the server changes mid-flight', async () => {
    const { putSpecs, stream, rerenderWithServer } = setupRestart();
    await openStatusTab();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    await screen.findByText(t.runtimeRestartStopping);

    rerenderWithServer('srv_2');
    await waitFor(() =>
      expect(screen.queryByText(t.runtimeRestartStopping)).not.toBeInTheDocument(),
    );
    expect(stream.subscribedServerIds).toEqual(['srv_1', 'srv_2']);

    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await act(async () => {
      await Promise.resolve();
    });
    // The remaining step only means anything while we watch THAT server.
    expect(putSpecs).toHaveLength(1);
  });

  it('aborts (without clearing the override) when the row disappears for good', async () => {
    vi.useFakeTimers();
    try {
      const { putSpecs, stream } = setupRestart();
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
      await act(async () => {
        await Promise.resolve();
      });
      expect(putSpecs).toHaveLength(1);

      // Row gone. Not yet terminal: the gateway keeps status in volatile RAM,
      // so a restart there empties the list for well under a second.
      stream.push([]);
      expect(screen.queryByText(t.runtimeRestartVanished)).not.toBeInTheDocument();

      await act(async () => {
        vi.advanceTimersByTime(RESTART_VANISH_GRACE_MS + 1000);
        await Promise.resolve();
      });
      stream.push([]);

      expect(screen.getByText(t.runtimeRestartVanished)).toBeInTheDocument();
      // PUTting a spec whose mapping may be gone would either 404 or
      // resurrect a spec the operator just deleted.
      expect(putSpecs).toHaveLength(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('does not abort on a transient empty frame: the row coming back resumes the sequence', async () => {
    const { spec, putSpecs, stream } = setupRestart();
    await openStatusTab();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));

    // A gateway restart: one empty frame, then the next sample refills it.
    stream.push([]);
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'draining' })]);
    expect(screen.queryByText(t.runtimeRestartVanished)).not.toBeInTheDocument();
    expect(await screen.findByText(t.runtimeRestartStopping)).toBeInTheDocument();

    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await waitFor(() => expect(putSpecs).toHaveLength(2));
    expect(putSpecs[1].body).toEqual(expectedBody(spec, ''));
  });

  it('refuses a second restart while one is in flight', async () => {
    const { putSpecs, stream } = setupRestart();
    await openStatusTab();
    const restartButton = await screen.findByRole('button', { name: t.runtimeRestart });
    fireEvent.click(restartButton);
    await waitFor(() => expect(putSpecs).toHaveLength(1));

    const busyButton = screen.getByRole('button', { name: t.runtimeRestart });
    expect(busyButton).toHaveAttribute('aria-disabled', 'true');
    fireEvent.click(busyButton);
    // Every other override write is locked too: any admin_state change
    // during the sequence would fight it.
    expect(screen.getByRole('button', { name: t.runtimeClearOverride })).toHaveAttribute(
      'aria-disabled',
      'true',
    );
    expect(putSpecs).toHaveLength(1);

    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await waitFor(() => expect(putSpecs).toHaveLength(2));
  });

  // Delete stays available while a restart waits. After the delete, the
  // clear's read for a later `stopped` frame of the old spec id answers
  // emptySpec (configured: false), and PUTting that empty document back would
  // earn a refusal (no binary): an error for a write nobody asked for. A spec
  // that is no longer configured has vanished.
  it('does not replay a spec deleted while the restart waited', async () => {
    const { putSpecs, stream, deletedSpecIds } = setupRestart();
    await openStatusTab();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));

    fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
    await waitForEnabledButton(t.runtimeSpecDelete);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecDelete }));
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.runtimeSpecDelete }),
    );
    await waitFor(() => expect(deletedSpecIds).toEqual(['map_1']));

    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    expect(await screen.findByText(t.runtimeRestartVanished)).toBeInTheDocument();
    // Give a PUT that should not happen every chance to happen.
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(putSpecs).toHaveLength(1);
  });

  // The spec PUT is an upsert: a clear PUT handled after the DELETE creates
  // the deleted spec again, with no override, so the agent may start it. The
  // clear's read can still answer the configured document until the DELETE
  // answers, so the clear waits for it; the next frame then finds the spec
  // vanished.
  it('holds the clear while a spec delete is in flight, then reports the spec vanished', async () => {
    const { fakeApi, putSpecs, stream, deletedSpecIds, storedSpecs } = setupRestart();
    await openStatusTab();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    const settleDelete = await deleteSpecHeldOpen(fakeApi, deletedSpecIds, storedSpecs);

    // The `stopped` frame lands inside the DELETE's round trip.
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(putSpecs).toHaveLength(1);

    await settleDelete('ok');
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    expect(await screen.findByText(t.runtimeRestartVanished)).toBeInTheDocument();
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(putSpecs).toHaveLength(1);
  });

  // The other outcome of the same wait: the spec is still there, so the
  // sequence clears its override rather than leaving the model
  // admission-blocked behind a vanished notice.
  it('clears the override after all when the in-flight delete fails', async () => {
    const { spec, fakeApi, putSpecs, stream, deletedSpecIds, storedSpecs } = setupRestart();
    await openStatusTab();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    const settleDelete = await deleteSpecHeldOpen(fakeApi, deletedSpecIds, storedSpecs);

    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(putSpecs).toHaveLength(1);

    await settleDelete('fail');
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await waitFor(() => expect(putSpecs).toHaveLength(2));
    expect(putSpecs[1].body).toEqual(expectedBody(spec, ''));
    expect(screen.queryByText(t.runtimeRestartVanished)).not.toBeInTheDocument();
  });

  // Deleted, then created again through Edit before the old process reported
  // `stopped`: the mapping has a configured spec again, but not the one the
  // restart forced down. Its admin_state is the operator's new choice, so
  // the old sequence must not clear it.
  it('does not clear the override of a spec created again after the delete', async () => {
    const { fakeApi, putSpecs, stream, deletedSpecIds, storedSpecs } = setupRestart();
    await openStatusTab();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    const settleDelete = await deleteSpecHeldOpen(fakeApi, deletedSpecIds, storedSpecs);
    await settleDelete('ok');

    // The mapping has no spec row now, and the new one gets its own id, which
    // is also what the clear's read then answers.
    const recordPut = fakeApi.putRuntimeSpec.getMockImplementation()!;
    fakeApi.putRuntimeSpec.mockImplementationOnce(async (mappingId, body) => {
      const createdAgain = { ...(await recordPut(mappingId, body)), id: 'spec_2' };
      storedSpecs[mappingId] = createdAgain;
      return createdAgain;
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    fireEvent.change(await screen.findByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/local/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(2));
    await screen.findByRole('button', { name: t.runtimeSpecCreate });

    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(putSpecs).toHaveLength(2);
    expect(screen.getByText(t.runtimeRestartVanished)).toBeInTheDocument();
  });
});

// The override writes PUT the whole document, and the spec cache is loaded
// once per mapping. A benchmark run unpins the server's pinned specs for its
// duration and pins them again afterwards, so a cache loaded during the run
// says `pinned: false`, and a body built from it would undo the re-pin. Each
// write therefore reads the spec first, inside its own bound, and builds its
// body from what the read returns.
describe('RuntimeAdminSection override writes read the spec fresh', () => {
  function setup() {
    const handles = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec({ pinned: false }) },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
    });
    handles.stream.setStatus('open');
    return handles;
  }

  // A spec read that stays in flight until the test lands it.
  function holdNextSpecRead(fakeApi: ReturnType<typeof renderSection>['fakeApi']) {
    let land: (spec: RuntimeSpec) => void = () => {};
    fakeApi.runtimeSpec.mockImplementationOnce(
      () =>
        new Promise<RuntimeSpec>((resolve) => {
          land = resolve;
        }),
    );
    return (spec: RuntimeSpec) =>
      act(async () => {
        land(spec);
        for (let i = 0; i < 10; i++) await Promise.resolve();
      });
  }

  it('Pin PUTs the pinned value the server holds, not the cached one', async () => {
    const { fakeApi, storedSpecs, putSpecs } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimePinRunning);
    // The run has ended and pinned the spec again; the cache still says false.
    storedSpecs.map_1 = fullSpec({ pinned: true });

    fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.pinned).toBe(true);
    expect(putSpecs[0].body).toEqual(expectedBody(fullSpec({ pinned: true }), 'force_running'));
    expect(fakeApi.runtimeSpec).toHaveBeenLastCalledWith('map_1');
  });

  it('Pin PUTs nothing when its read fails, says why and releases the lock', async () => {
    const { fakeApi, putSpecs } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimePinRunning);
    fakeApi.runtimeSpec.mockRejectedValueOnce(new Error('runtime spec unavailable'));

    fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));

    expect(await screen.findByText('runtime spec unavailable')).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
    await waitFor(() =>
      expect(screen.getByRole('button', { name: t.runtimePinRunning })).not.toHaveAttribute(
        'aria-disabled',
      ),
    );
  });

  // The read is committed to the cache like any other read, so the row shows
  // what it found even when the write it was made for then fails.
  it('shows what Pin read even when its write then fails', async () => {
    const { fakeApi, storedSpecs } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimePinRunning);
    storedSpecs.map_1 = fullSpec({ pinned: false, admin_state: 'force_running' });
    fakeApi.putRuntimeSpec.mockRejectedValueOnce(new Error('write refused'));

    fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));

    expect(await screen.findByText('write refused')).toBeInTheDocument();
    expect(fakeApi.putRuntimeSpec).toHaveBeenCalledTimes(1);
    expect(await screen.findByRole('button', { name: t.runtimeClearOverride })).toBeInTheDocument();
    // An override is in force now: there is nothing left to pin.
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
  });

  // A form save that commits while the read is in flight makes the cache
  // refuse the read, so the action builds its body on the saved document the
  // cache holds, not on the refused snapshot, and what the form changed
  // survives. A write takes its cache ticket when it is sent, after its read,
  // so the form save is the older write, and the override's answer, which
  // the server now holds, still becomes the row.
  it.each(['runtimePinRunning', 'runtimeRestart'] as const)(
    '%s builds on a form save that commits during its read and keeps its answer in the row',
    async (action) => {
      const { fakeApi, putSpecs, storedSpecs } = setup();
      await openStatusTab();
      await waitForEnabledButton(t[action]);
      const landRead = holdNextSpecRead(fakeApi);
      fireEvent.click(screen.getByRole('button', { name: t[action] }));

      fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
      fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
      fireEvent.change(await screen.findByLabelText(t.runtimeSpecBinary), {
        target: { value: '/opt/llama/bin/llama-server' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.admin_state).toBe('');
      const saved = storedSpecs.map_1;
      expect(saved.binary).toBe('/opt/llama/bin/llama-server');
      await screen.findByRole('button', { name: t.runtimeSpecCreate });

      // Served before the save, so it still carries the old binary.
      await landRead(fullSpec({ pinned: false }));
      await waitFor(() => expect(putSpecs).toHaveLength(2));
      // Pin on a running spec pins it running; a restart begins with force_stopped.
      const written = action === 'runtimeRestart' ? 'force_stopped' : 'force_running';
      expect(putSpecs[1].body).toEqual(expectedBody(saved, written));

      await openStatusTab();
      expect(
        await screen.findByRole('button', { name: t.runtimeClearOverride }),
      ).toBeInTheDocument();
      expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
    },
  );

  // A read that commits after the form save is newer than the save, and the
  // cache keeps it for the writes too (`commitSpecRead` puts it in the entry
  // `readSpecForWrite` falls back on). Here the spec is pinned again outside
  // this section after the save, and an Edit opened and cancelled reads it, so
  // the action whose own read the save made the cache refuse keeps the pin
  // rather than writing the save's `pinned: false` back.
  it('Pin builds on a read that committed after the form save, not on the save', async () => {
    const { fakeApi, putSpecs, storedSpecs } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimePinRunning);
    const landRead = holdNextSpecRead(fakeApi);
    fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));

    fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    fireEvent.change(await screen.findByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/llama/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.pinned).toBe(false);
    await screen.findByRole('button', { name: t.runtimeSpecCreate });

    const repinned = { ...storedSpecs.map_1, pinned: true };
    storedSpecs.map_1 = repinned;
    const readsBefore = fakeApi.runtimeSpec.mock.calls.length;
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByRole('button', { name: t.save });
    expect(fakeApi.runtimeSpec.mock.calls).toHaveLength(readsBefore + 1);
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));
    await screen.findByRole('button', { name: t.runtimeSpecCreate });

    // Served before the save, so the cache refuses it.
    await landRead(fullSpec({ pinned: false }));
    await waitFor(() => expect(putSpecs).toHaveLength(2));
    expect(putSpecs[1].body).toEqual(expectedBody(repinned, 'force_running'));
    expect(putSpecs[1].body.pinned).toBe(true);
  });

  it('Restart stops the spec with the document the server holds', async () => {
    const { storedSpecs, putSpecs } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimeRestart);
    storedSpecs.map_1 = fullSpec({ pinned: true });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toEqual(expectedBody(fullSpec({ pinned: true }), 'force_stopped'));
  });

  it('Restart clears the override with the document the server holds once the spec stopped', async () => {
    const { storedSpecs, putSpecs, stream } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimeRestart);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.pinned).toBe(false);
    // Pinned again while the sequence waited for `stopped`: the cache holds
    // the force_stopped write's answer, which still says false.
    const repinned = { ...storedSpecs.map_1, pinned: true };
    storedSpecs.map_1 = repinned;

    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);

    await waitFor(() => expect(putSpecs).toHaveLength(2));
    expect(putSpecs[1].body).toEqual(expectedBody(repinned, ''));
    expect(putSpecs[1].body.pinned).toBe(true);
  });

  it('Restart PUTs nothing when its first read fails, and ends the sequence', async () => {
    const { fakeApi, putSpecs } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimeRestart);
    fakeApi.runtimeSpec.mockRejectedValueOnce(new Error('runtime spec unavailable'));

    fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));

    expect(await screen.findByText('runtime spec unavailable')).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
    await waitFor(() =>
      expect(screen.queryByText(t.runtimeRestartStopping)).not.toBeInTheDocument(),
    );
  });

  it('Restart sends no clear when the read before it fails, and ends the sequence', async () => {
    const { fakeApi, putSpecs, stream } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimeRestart);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    fakeApi.runtimeSpec.mockRejectedValueOnce(new Error('runtime spec unavailable'));

    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);

    expect(await screen.findByText('runtime spec unavailable')).toBeInTheDocument();
    expect(putSpecs).toHaveLength(1);
    await waitFor(() =>
      expect(screen.queryByText(t.runtimeRestartClearing)).not.toBeInTheDocument(),
    );
  });

  // The clear's flow leaves `waiting` before its read, so a further `stopped`
  // frame that lands while the read is in flight starts no second clear.
  it('starts one clear however many stopped frames land during its read', async () => {
    const { fakeApi, putSpecs, stream } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimeRestart);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    const landRead = holdNextSpecRead(fakeApi);
    const readsBefore = fakeApi.runtimeSpec.mock.calls.length;

    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await landRead(fullSpec({ pinned: false, admin_state: 'force_stopped' }));

    await waitFor(() => expect(putSpecs).toHaveLength(2));
    expect(fakeApi.runtimeSpec.mock.calls.length - readsBefore).toBe(1);
    await act(async () => {
      for (let i = 0; i < 10; i++) await Promise.resolve();
    });
    expect(putSpecs).toHaveLength(2);
  });

  // A spec DELETE confirmed while an action's read is in flight. The read can
  // still answer the configured document, and the spec PUT is an upsert, so a
  // write built on it would create the deleted spec again. The action writes
  // nothing and ends, whether the DELETE is still in flight when the read
  // lands or has already committed (the cache then holds the unconfigured
  // document, which the action takes over the refused read).
  it.each(['runtimePinRunning', 'runtimeRestart'] as const)(
    '%s writes nothing while a spec delete confirmed during its read is in flight',
    async (action) => {
      const { fakeApi, putSpecs, deletedSpecIds, storedSpecs } = setup();
      await openStatusTab();
      await waitForEnabledButton(t[action]);
      const landRead = holdNextSpecRead(fakeApi);
      fireEvent.click(screen.getByRole('button', { name: t[action] }));
      const settleDelete = await deleteSpecHeldOpen(fakeApi, deletedSpecIds, storedSpecs);

      await landRead(fullSpec({ pinned: false }));
      expect(putSpecs).toHaveLength(0);

      await settleDelete('ok');
      await openStatusTab();
      await waitFor(() =>
        expect(screen.queryByText(t.runtimeRestartStopping)).not.toBeInTheDocument(),
      );
      expect(putSpecs).toHaveLength(0);
    },
  );

  it.each(['runtimePinRunning', 'runtimeRestart'] as const)(
    '%s writes nothing when a spec delete commits during its read',
    async (action) => {
      const { fakeApi, putSpecs, deletedSpecIds, storedSpecs } = setup();
      await openStatusTab();
      await waitForEnabledButton(t[action]);
      const landRead = holdNextSpecRead(fakeApi);
      fireEvent.click(screen.getByRole('button', { name: t[action] }));
      const settleDelete = await deleteSpecHeldOpen(fakeApi, deletedSpecIds, storedSpecs);
      await settleDelete('ok');

      // Served before the DELETE, so it still says configured.
      await landRead(fullSpec({ pinned: false }));

      expect(putSpecs).toHaveLength(0);
      await openStatusTab();
      await waitFor(() =>
        expect(screen.queryByText(t.runtimeRestartStopping)).not.toBeInTheDocument(),
      );
      expect(putSpecs).toHaveLength(0);
    },
  );

  // A mapping delete leaves no cache entry at all, which the action reads as
  // the unconfigured document too.
  it('Pin writes nothing when the spec and then its mapping are deleted during its read', async () => {
    const { fakeApi, putSpecs, deletedSpecIds, deletedMappingIds, storedSpecs } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimePinRunning);
    const landRead = holdNextSpecRead(fakeApi);
    fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
    const settleDelete = await deleteSpecHeldOpen(fakeApi, deletedSpecIds, storedSpecs);
    await settleDelete('ok');
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    fireEvent.click(await screen.findByRole('button', { name: t.mappingDelete }));
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.mappingDelete }),
    );
    await waitFor(() => expect(deletedMappingIds).toEqual(['map_1']));

    await landRead(fullSpec({ pinned: false }));

    expect(putSpecs).toHaveLength(0);
  });

  // The clear's read with a spec DELETE confirmed while it is in flight: the
  // clear sends nothing and goes back to waiting, and a frame after the
  // DELETE has settled decides. The spec is gone by then, so nothing creates
  // it again.
  it('holds a clear whose read a spec delete overtook, then reports the spec vanished', async () => {
    const { fakeApi, putSpecs, stream, deletedSpecIds, storedSpecs } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimeRestart);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    const landRead = holdNextSpecRead(fakeApi);
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    expect(await screen.findByText(t.runtimeRestartClearing)).toBeInTheDocument();
    const settleDelete = await deleteSpecHeldOpen(fakeApi, deletedSpecIds, storedSpecs);

    await landRead(fullSpec({ pinned: false, admin_state: 'force_stopped' }));
    expect(putSpecs).toHaveLength(1);

    await settleDelete('ok');
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    expect(await screen.findByText(t.runtimeRestartVanished)).toBeInTheDocument();
    await act(async () => {
      for (let i = 0; i < 10; i++) await Promise.resolve();
    });
    expect(putSpecs).toHaveLength(1);
  });

  it('sends no clear when a spec delete commits during its read', async () => {
    const { fakeApi, putSpecs, stream, deletedSpecIds, storedSpecs } = setup();
    await openStatusTab();
    await waitForEnabledButton(t.runtimeRestart);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    const landRead = holdNextSpecRead(fakeApi);
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    expect(await screen.findByText(t.runtimeRestartClearing)).toBeInTheDocument();
    const settleDelete = await deleteSpecHeldOpen(fakeApi, deletedSpecIds, storedSpecs);
    await settleDelete('ok');

    // Served before the DELETE, so it still says configured.
    await landRead(fullSpec({ pinned: false, admin_state: 'force_stopped' }));

    expect(await screen.findByText(t.runtimeRestartVanished)).toBeInTheDocument();
    expect(putSpecs).toHaveLength(1);
  });

  // An action whose section unmounts while its read is in flight sends
  // nothing when the read then lands.
  it.each(['runtimePinRunning', 'runtimeRestart'] as const)(
    '%s sends nothing when the section unmounts during its read',
    async (action) => {
      const { fakeApi, putSpecs, detachSection } = setup();
      await openStatusTab();
      await waitForEnabledButton(t[action]);
      const landRead = holdNextSpecRead(fakeApi);
      fireEvent.click(screen.getByRole('button', { name: t[action] }));

      detachSection();
      await landRead(fullSpec({ pinned: true }));

      expect(putSpecs).toHaveLength(0);
    },
  );

  // Each read runs inside its write's existing bound. A read that lands after
  // the bound gave the write up sends nothing: the operator has already been
  // told it was abandoned, and the lock is free for another action.
  it('sends no Pin whose read landed after the watchdog gave it up', async () => {
    vi.useFakeTimers();
    try {
      const { fakeApi, putSpecs } = setup();
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      const landRead = holdNextSpecRead(fakeApi);
      fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
      await act(async () => {
        vi.advanceTimersByTime(OVERRIDE_WRITE_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeWriteTimeout)).toBeInTheDocument();

      await landRead(fullSpec({ pinned: true }));

      expect(putSpecs).toHaveLength(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it('sends no Restart stop whose read landed after the stop deadline gave it up', async () => {
    vi.useFakeTimers();
    try {
      const { fakeApi, putSpecs } = setup();
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      const landRead = holdNextSpecRead(fakeApi);
      fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
      await act(async () => {
        vi.advanceTimersByTime(RESTART_STOP_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeRestartTimeout)).toBeInTheDocument();

      await landRead(fullSpec({ pinned: true }));

      expect(putSpecs).toHaveLength(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it('sends no Restart clear whose read landed after the clear deadline gave it up', async () => {
    vi.useFakeTimers();
    try {
      const { fakeApi, putSpecs, stream } = setup();
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
      await act(async () => {
        for (let i = 0; i < 10; i++) await Promise.resolve();
      });
      expect(putSpecs).toHaveLength(1);
      const landRead = holdNextSpecRead(fakeApi);
      stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
      await act(async () => {
        vi.advanceTimersByTime(OVERRIDE_WRITE_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeRestartClearTimeout)).toBeInTheDocument();

      await landRead(fullSpec({ pinned: false, admin_state: 'force_stopped' }));

      expect(putSpecs).toHaveLength(1);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe('RuntimeAdminSection file mode (spec §10.2)', () => {
  const fileConfig = {
    router_listen: 9000,
    max_processes: 3,
    gpu_budgets: [{ index: 0, budget_mb: 46000 }],
    specs: [
      {
        id: 'rs1',
        model: 'File-Alpha',
        upstream_model: 'file-alpha',
        binary: '/opt/llama/llama-server',
        args: ['--model', '/models/alpha.gguf'],
        env: { HF_TOKEN: '***' },
        gpus: [{ index: 0, vram_mb: 20000 }],
        listen_port: 0,
        idle_timeout_seconds: 900,
        pinned: true,
        admin_state: '',
      },
      {
        id: 'rs2',
        model: 'File-Bravo',
        upstream_model: 'file-bravo',
        binary: '/opt/vllm/vllm',
        args: [],
        env: {},
        gpus: [{ index: 0, vram_mb: 21000 }],
        listen_port: 0,
        idle_timeout_seconds: 0,
        pinned: false,
        admin_state: '',
      },
    ],
    coresident: [['rs1', 'rs2']],
    etag: 'abc123',
  };

  function renderFileMode(config: unknown = fileConfig, extra: Partial<RuntimeReportContent> = {}) {
    return renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Gateway-Alpha' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }),
      },
      statusRows: [makeStatus({ spec_id: 'rs1', model: 'file-alpha' })],
      report: fileModeReport(config, extra),
    });
  }

  it('announces file mode and marks the gateway-side specs as ineffective', async () => {
    renderFileMode();
    expect(await screen.findByText(t.runtimeManagedLocally)).toBeInTheDocument();
    // The "ineffective specs" banner renders after the file-mode heading (a
    // separate part of the async file-mode load), so await it rather than read
    // it synchronously — a plain getByText races the render under CI load.
    expect(await screen.findByText(t.runtimeIneffectiveSpecs)).toBeInTheDocument();
  });

  it('offers a Binaries tab that also shows in file mode', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('tab', { name: t.binariesTab }));
    expect(await screen.findByText(t.binariesEmpty)).toBeInTheDocument();
    cleanup();
    renderFileMode();
    await screen.findByText(t.runtimeManagedLocally);
    expect(screen.getByRole('tab', { name: t.binariesTab })).toBeInTheDocument();
  });

  it('fills the spec form binary from the server inventory and still takes free text', async () => {
    renderSection({
      binaries: [
        {
          path: '/opt/llama/llama-server',
          kind: 'llama_server',
          version: 'b1',
          version_override: '',
          effective_version: 'b1',
          build: '',
          commit: '',
          version_source: 'agent',
          source: 'agent',
          allowed: true,
          reported_at: '',
          execution: 'native',
          distro: '',
          exec_path: '/opt/llama/llama-server',
        } satisfies ServerBinary,
      ],
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    const field = await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.mouseDown(field);
    fireEvent.click(await screen.findByText('/opt/llama/llama-server'));
    expect((field as HTMLInputElement).value).toBe('/opt/llama/llama-server');
    fireEvent.change(field, { target: { value: '/somewhere/else' } });
    expect((field as HTMLInputElement).value).toBe('/somewhere/else');
  });

  it('offers an RPC tab that renders the member settings, and hides it in file mode', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('tab', { name: t.rpcTab }));
    expect(await screen.findByLabelText(t.rpcMemberEnabledLabel)).toBeInTheDocument();
    cleanup();
    renderFileMode();
    await screen.findByText(t.runtimeManagedLocally);
    expect(screen.queryByRole('tab', { name: t.rpcTab })).not.toBeInTheDocument();
  });

  it('names a cluster member row on the Live-Status tab and in its log view', async () => {
    const { stream } = renderSection({
      statusRows: [
        makeStatus({
          spec_id: 'rpca_rspec_1_srv_1',
          kind: 'rpc_server',
          model: '',
          display_name: 'RPC (big)(Head)',
          pid: 4300,
        }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();
    const row = inRowWith('4300');
    const name = row.getByText('RPC (big)(Head)');
    expect(name).toHaveAccessibleDescription('rpca_rspec_1_srv_1');
    // The column's other names are body2 too.
    expect(name).toHaveClass('MuiTypography-body2');
    // A member is no mapping row: no "unresolved" marker.
    expect(row.queryByText(t.runtimeStatusUnresolvedShort)).not.toBeInTheDocument();
    fireEvent.click(row.getByRole('button', { name: t.runtimeLogs }));
    expect(await screen.findByRole('dialog')).toHaveTextContent('RPC (big)(Head)');
  });

  it('shows a cluster member row without a display name by its id, without the unresolved marker', async () => {
    const { stream } = renderSection({
      statusRows: [
        makeStatus({ spec_id: 'rpcm_old', kind: 'rpc_server', model: '', pid: 4301 }),
        // A plain row no mapping matches: its marker proves the spec loads have
        // settled, so the member row's missing marker is not just "too early".
        makeStatus({ spec_id: 'spec_orphan', model: 'orphan-model', pid: 4302 }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();
    expect(await screen.findByText(t.runtimeStatusUnresolvedShort)).toBeInTheDocument();
    const row = inRowWith('4301');
    expect(row.getByText('rpcm_old')).toBeInTheDocument();
    expect(row.queryByText(t.runtimeStatusUnresolvedShort)).not.toBeInTheDocument();
  });

  it('feeds the RPC tab from its own status stream instead of opening a second one', async () => {
    const { fakeApi, stream } = renderSection({
      statusRows: [makeStatus({ spec_id: 'rpcm_live', kind: 'rpc_server' })],
    });
    fireEvent.click(await screen.findByRole('tab', { name: t.rpcTab }));
    const region = await screen.findByRole('region', { name: t.rpcStatusTitle });
    expect(await within(region).findByText('rpcm_live')).toBeInTheDocument();
    expect(fakeApi.subscribeRuntimeStatus).toHaveBeenCalledTimes(1);
    expect(stream.subscribedServerIds).toHaveLength(1);
  });

  it('turns every edit affordance off: no spec form, no co-residency editor, no budget form, no overrides', async () => {
    const { stream } = renderFileMode();
    await screen.findByText(t.runtimeManagedLocally);

    // Specs: no create, no row actions.
    expect(screen.queryByRole('button', { name: t.runtimeSpecCreate })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimeSpecEditAction })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimeSpecDelete })).not.toBeInTheDocument();

    // Co-residency: no editor at all -- the agent keeps its co-residency in its
    // own file, and what the live editor writes (the gateway-side mode and
    // verdicts) is not what is in force -- and the tab says why instead of
    // showing an empty or greyed-out one.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeCoresidency }));
    expect(await screen.findByText(t.coresidencyFileMode)).toBeInTheDocument();
    expect(screen.queryByRole('option')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.coresidencyModeOptIn })).not.toBeInTheDocument();
    expect(
      screen.queryByRole('group', { name: t.coresidencyMemberControl('File-Alpha') }),
    ).toBeNull();

    // Limits: read-only, no Save, no fields.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLimits }));
    await screen.findByText(t.runtimeMaxProcesses, { exact: false });
    expect(screen.queryByRole('button', { name: t.save })).not.toBeInTheDocument();
    expect(screen.queryByLabelText(t.runtimeMaxProcesses)).not.toBeInTheDocument();
    expect(screen.queryByLabelText(t.runtimeGpuBudget)).not.toBeInTheDocument();

    // Status: live rows still work (they ride the sample), overrides do not
    // (the admin override lives in the gateway document file mode ignores).
    stream.setStatus('open');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
    expect(await screen.findByText('file-alpha')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimeRestart })).not.toBeInTheDocument();
  });

  it('renders specs from the report config, not from the gateway CRUD data, and offers no co-residency editor', async () => {
    renderFileMode();
    await screen.findByText(t.runtimeManagedLocally);

    expect(await screen.findByText('File-Alpha')).toBeInTheDocument();
    expect(screen.getByText('File-Bravo')).toBeInTheDocument();
    // The gateway-side mapping is NOT what file mode shows.
    expect(screen.queryByText('Gateway-Alpha')).not.toBeInTheDocument();

    // The gateway's own mapping is no more offered for pairing than shown: the
    // co-residency tab is the file-mode sentence, not an editor over CRUD data.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeCoresidency }));
    expect(await screen.findByText(t.coresidencyFileMode)).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: /Gateway-Alpha/ })).not.toBeInTheDocument();
    expect(screen.queryByText('Gateway-Alpha')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLimits }));
    expect(await screen.findByText('3')).toBeInTheDocument();
    expect(screen.getByText('46000', { exact: false })).toBeInTheDocument();
  });

  // Correction 5: parse_error is the agent saying it could not read its own
  // config file. In that state `config` is unusable, so it must not be shown.
  //
  // C2 fix round: the field carries a CODE from a closed set
  // (`json_syntax`, `duplicate_spec_id`, `file_missing`, `read_failed`, and
  // the agent's `unclassified` floor), never free text -- so the operator must
  // be shown a sentence, not the identifier. The gating stays truthiness-based,
  // which is why the unknown-code case below still suppresses the config
  // exactly as a known one does.
  it('surfaces parse_error as a sentence, not a code, and stops rendering config', async () => {
    renderFileMode(fileConfig, { parse_error: 'json_syntax' });
    expect(
      await screen.findByText(`${t.runtimeParseError} ${t.runtimeParseErrorJsonSyntax}`),
    ).toBeInTheDocument();
    // The raw code never reaches the operator.
    expect(screen.queryByText('json_syntax', { exact: false })).not.toBeInTheDocument();
    expect(screen.queryByText('File-Alpha')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('tab', { name: t.runtimeCoresidency }));
    expect(await screen.findByText(t.coresidencyFileMode)).toBeInTheDocument();
    expect(screen.queryByText('File-Bravo')).not.toBeInTheDocument();
  });

  it('maps the duplicate_spec_id code to its own sentence', async () => {
    renderFileMode(fileConfig, { parse_error: 'duplicate_spec_id' });
    expect(
      await screen.findByText(`${t.runtimeParseError} ${t.runtimeParseErrorDuplicateSpecId}`),
    ).toBeInTheDocument();
    expect(screen.queryByText('duplicate_spec_id', { exact: false })).not.toBeInTheDocument();
  });

  // #430: the code of a hand-authored runtime.json whose log_files is invalid.
  it('maps the invalid_log_files code to its own sentence', async () => {
    renderFileMode(fileConfig, { parse_error: 'invalid_log_files' });
    expect(
      await screen.findByText(`${t.runtimeParseError} ${t.runtimeParseErrorInvalidLogFiles}`),
    ).toBeInTheDocument();
    expect(screen.queryByText('invalid_log_files', { exact: false })).not.toBeInTheDocument();
    expect(
      screen.queryByText(t.runtimeParseErrorUnknown, { exact: false }),
    ).not.toBeInTheDocument();
  });

  // #257: the agent's code for a hand-authored runtime.json whose config_files
  // carries a bad or repeated name. The gateway's allow-list relays it
  // (runtimeReportParseErrorCodes) and this map must translate it: a code the
  // map does not know degrades to "the reason was not reported", which drops
  // exactly the diagnosis the code exists to deliver.
  it('maps the invalid_config_file_name code to its own sentence', async () => {
    renderFileMode(fileConfig, { parse_error: 'invalid_config_file_name' });
    expect(
      await screen.findByText(`${t.runtimeParseError} ${t.runtimeParseErrorInvalidConfigFileName}`),
    ).toBeInTheDocument();
    expect(
      screen.queryByText('invalid_config_file_name', { exact: false }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByText(t.runtimeParseErrorUnknown, { exact: false }),
    ).not.toBeInTheDocument();
    expect(screen.queryByText('File-Alpha')).not.toBeInTheDocument();
  });

  // A1: the two ACCESS codes. They are the reason this whole mechanism was
  // reachable-but-unreachable for the most ordinary file-mode failure there
  // is -- the agent swallowed a missing or unreadable runtime.json entirely,
  // so the operator got the "nothing configured" screen with no hint that a
  // file was supposed to be there. Each must render its OWN sentence: the
  // shared fallback would put "the file is gone" and "the file's permissions
  // are wrong" behind the same words, which is the distinction the operator
  // is here for.
  it.each([
    ['file_missing', 'runtimeParseErrorFileMissing'],
    ['read_failed', 'runtimeParseErrorReadFailed'],
  ] as const)('maps the %s access code to its own sentence', async (code, key) => {
    renderFileMode(fileConfig, { parse_error: code });
    expect(await screen.findByText(`${t.runtimeParseError} ${t[key]}`)).toBeInTheDocument();
    // Neither the raw code nor the generic fallback reaches the operator.
    expect(screen.queryByText(code, { exact: false })).not.toBeInTheDocument();
    expect(
      screen.queryByText(t.runtimeParseErrorUnknown, { exact: false }),
    ).not.toBeInTheDocument();
    // The config is unusable in this state for the same reason a parse
    // failure makes it unusable, so the same suppression applies.
    expect(screen.queryByText('File-Alpha')).not.toBeInTheDocument();
  });

  // A code this build does not know: the agent's `unclassified` floor, a code
  // added on the agent side ahead of the portal, or the gateway's own generic
  // constant for a value outside its allow-list. All three must degrade to
  // one honest sentence rather than printing an identifier -- and must still
  // suppress the unusable config, which is why the gate is truthiness and not
  // a code lookup.
  it('falls back to the unknown-reason sentence for a code it does not recognise', async () => {
    renderFileMode(fileConfig, { parse_error: 'config parse error' });
    expect(
      await screen.findByText(`${t.runtimeParseError} ${t.runtimeParseErrorUnknown}`),
    ).toBeInTheDocument();
    expect(screen.queryByText('File-Alpha')).not.toBeInTheDocument();
  });

  // The HEALTHY file-mode path, which four rounds of review never asked
  // about: `parse_error` is `omitempty`, so a healthy agent sends no field at
  // all. The gateway used to fabricate one here (its redaction had no
  // empty-input case), which meant every healthy file-mode server showed the
  // parse-error banner with its config view suppressed, permanently. Fixed on
  // the backend; this pins the frontend half of the same contract.
  it('shows no parse-error banner at all when the agent reports none', async () => {
    renderFileMode();
    expect(await screen.findByText(t.runtimeManagedLocally)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeParseError, { exact: false })).not.toBeInTheDocument();
    expect(screen.queryByText(t.runtimeConfigUnavailable)).not.toBeInTheDocument();
    // ... and the config it could not have parsed is on screen.
    expect(screen.getByText('File-Alpha')).toBeInTheDocument();
  });

  // Correction 6: `config` is typed `unknown` on purpose -- it is whatever
  // the agent's file contained. A malformed agent-supplied config must never
  // blank or crash the admin screen.
  it('survives a structurally malformed config: renders what parses, flags what does not', async () => {
    renderFileMode({
      max_processes: 'three',
      gpu_budgets: 'nope',
      specs: [
        {
          id: 'rs1',
          model: 'File-Alpha',
          binary: '/opt/llama/llama-server',
          gpus: [{ index: 0, vram_mb: 20000 }],
        },
        'garbage',
        { id: 42 },
      ],
    });

    expect(await screen.findByText(t.runtimeManagedLocally)).toBeInTheDocument();
    expect(await screen.findByText('File-Alpha')).toBeInTheDocument();
    expect(screen.getByText(t.runtimeConfigUnrecognised)).toBeInTheDocument();
  });

  it('survives a config that is not an object at all', async () => {
    renderFileMode('not-an-object');
    expect(await screen.findByText(t.runtimeManagedLocally)).toBeInTheDocument();
    expect(screen.getByText(t.runtimeConfigUnrecognised)).toBeInTheDocument();
  });

  it('presents no writable UI while the report GET is still pending', async () => {
    const { fakeApi } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      reportPending: true,
      gpuBudgets: [
        { vendor: '', index: 0, budget_mb: 40000, expected_uuid: '', expected_name: '' },
      ],
    });

    await screen.findByText('gw-model');
    expect(screen.queryByRole('button', { name: t.runtimeSpecCreate })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimeSpecEditAction })).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLimits }));
    await screen.findByText(t.loading);
    expect(screen.queryByRole('button', { name: t.save })).not.toBeInTheDocument();
    expect(fakeApi.putGpuBudgets).not.toHaveBeenCalled();
    expect(fakeApi.putRuntimeSpec).not.toHaveBeenCalled();
  });

  it('stays writable for a gateway-source report', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      report: makeReport({
        available: true,
        agent_version: '0.2.0',
        agent_features: ['runtime_manager'],
        report: { source: 'gateway', collected_at: '2026-07-16T12:00:00Z', config: {} },
      }),
    });

    expect(await screen.findByRole('button', { name: t.runtimeSpecCreate })).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeManagedLocally)).not.toBeInTheDocument();
  });
});

describe('RuntimeAdminSection feature-mismatch banner (spec §9)', () => {
  function renderWithFeatures(features: string[], statusRows: RuntimeStatus[] = []) {
    return renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }),
      },
      statusRows,
      report: makeReport({ agent_version: '0.1.4', agent_features: features }),
    });
  }

  it('explains the silence when specs exist, nothing is reported, and the agent lacks runtime_manager', async () => {
    renderWithFeatures(['proxy_status']);
    expect(await screen.findByText(t.runtimeFeatureMismatch)).toBeInTheDocument();
    // Naming the reported version is the point: it says WHAT to upgrade.
    expect(screen.getByText('0.1.4', { exact: false })).toBeInTheDocument();
  });

  it('stays quiet when the agent does declare runtime_manager', async () => {
    renderWithFeatures(['runtime_manager']);
    await screen.findByText('gw-model');
    expect(screen.queryByText(t.runtimeFeatureMismatch)).not.toBeInTheDocument();
  });

  it('stays quiet when the stream is reporting processes anyway', async () => {
    const { stream } = renderWithFeatures([], [makeStatus({ spec_id: 'spec_1' })]);
    stream.setStatus('open');
    await screen.findByText('gw-model');
    expect(screen.queryByText(t.runtimeFeatureMismatch)).not.toBeInTheDocument();
  });

  it('stays quiet when no spec is configured at all', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: unconfiguredSpec('map_1') },
      report: makeReport({ agent_version: '0.1.4', agent_features: [] }),
    });
    await screen.findByText('gw-model');
    expect(screen.queryByText(t.runtimeFeatureMismatch)).not.toBeInTheDocument();
  });
});

describe('RuntimeAdminSection GPU-selection portal hints (advisory, never block Save)', () => {
  it('warns prominently when args mode is on and the agent lacks gpu_selection', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          id: 'spec_1',
          mapping_id: 'map_1',
          set_visible_devices: true,
          visible_devices_mode: 'args',
          args: ['--device', '${CUDA_DEVICES}'],
          gpus: [{ vendor: '', index: 0, vram_estimate_mb: 1000, vram_measured_mb: 0 }],
        }),
      },
      report: makeReport({ agent_version: '0.3.0', agent_features: ['runtime_manager'] }),
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    // exact: false, not new RegExp(...): the rendered Alert appends
    // " (Agent version: X)" after the translated sentence, and the sentence
    // itself contains literal parentheses -- unescaped in a RegExp those are
    // capture-group syntax, not literal characters, so `new RegExp(t.foo)`
    // can never match text containing `t.foo`'s own parens. `exact: false`
    // is the established partial-match idiom already used throughout this
    // file (e.g. runtimeSpecArgsCommandLine, runtimeSpecPlaceholderInvalid).
    expect(
      await screen.findByText(t.runtimeSpecAgentTooOldArgs, { exact: false }),
    ).toBeInTheDocument();
  });

  it('warns that ${METAL_DEVICES} needs a macOS host when the agent OS is not darwin', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          id: 'spec_1',
          mapping_id: 'map_1',
          set_visible_devices: true,
          visible_devices_mode: 'args',
          args: ['--device', '${METAL_DEVICES}'],
          gpus: [{ vendor: '', index: 0, vram_estimate_mb: 1000, vram_measured_mb: 0 }],
        }),
      },
      // makeHardware(...) reports os:'linux' (non-macOS) — see GOTCHAS.
      hardware: makeHardware([{ index: 0, name: 'Card', memory_total_bytes: 0 }]),
      report: makeReport({
        agent_version: '0.4.0',
        agent_features: ['runtime_manager', 'gpu_selection'],
      }),
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    expect(await screen.findByText(t.runtimeSpecMetalNonMacos)).toBeInTheDocument();
  });

  it('does not warn about Metal when the agent OS is darwin', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          id: 'spec_1',
          mapping_id: 'map_1',
          set_visible_devices: true,
          visible_devices_mode: 'args',
          args: ['--device', '${METAL_DEVICES}'],
          gpus: [{ vendor: '', index: 0, vram_estimate_mb: 1000, vram_measured_mb: 0 }],
        }),
      },
      hardware: makeHardware(
        [{ index: 0, name: 'Apple M3', memory_total_bytes: 0 }],
        'darwin 15.1',
      ),
      report: makeReport({ agent_version: '0.4.0', agent_features: ['gpu_selection'] }),
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary); // form is open
    expect(screen.queryByText(t.runtimeSpecMetalNonMacos)).not.toBeInTheDocument();
  });
});

// ---------------------------------------------------------------------------
// Task 22 fix round 1. Three production-reachable paths that had no test at
// all -- and they are exactly the ones that were broken -- plus the bounded
// writes, the stronger unmount observation, and the gateway/upstream name
// pair.
// ---------------------------------------------------------------------------

describe('RuntimeAdminSection restart-state gate (fix round 1, I1)', () => {
  // A restart is force_stopped -> await `stopped` -> clear. On the agent side
  // that middle step can only ever arrive for a spec that has something to
  // stop or a resting state applyConfig resets:
  //   - force_stopped with no live process is a no-op
  //     (server-agent/internal/runtime/manager.go:724-728), and
  //   - applyConfig's changed-spec reset deliberately EXCLUDES
  //     StateNotPermitted and StatePendingVRAMUnknown (:676-698, the "I6"
  //     comment) while it does reset start_failed/crashed/backoff.
  // So on `stopped`, `pending_vram_unknown` and `not_permitted` the wait can
  // never be satisfied: the UI would spin for the full bound, report a
  // timeout, and leave force_stopped in place -- which makes the model
  // admission-blocked (manager.go ErrAdmissionBlocked) until a human clears
  // it by hand. A UI action would have made a model unavailable and reported
  // it as a timeout.
  function fourStates() {
    const rows: { specId: string; mappingId: string; gw: string; model: string; state: string }[] =
      [
        {
          specId: 'spec_run',
          mappingId: 'map_run',
          gw: 'Gw-Run',
          model: 'up-run',
          state: 'running',
        },
        {
          specId: 'spec_stop',
          mappingId: 'map_stop',
          gw: 'Gw-Stop',
          model: 'up-stop',
          state: 'stopped',
        },
        {
          specId: 'spec_vram',
          mappingId: 'map_vram',
          gw: 'Gw-Vram',
          model: 'up-vram',
          state: 'pending_vram_unknown',
        },
        {
          specId: 'spec_perm',
          mappingId: 'map_perm',
          gw: 'Gw-Perm',
          model: 'up-perm',
          state: 'not_permitted',
        },
      ];
    return renderSection({
      mappings: rows.map((r) => makeMapping({ id: r.mappingId, gateway_model_name: r.gw })),
      specsByMappingId: Object.fromEntries(
        rows.map((r) => [r.mappingId, fullSpec({ id: r.specId, mapping_id: r.mappingId })]),
      ),
      statusRows: rows.map((r) =>
        makeStatus({ spec_id: r.specId, model: r.model, state: r.state }),
      ),
    });
  }

  it('offers Restart only where a `stopped` frame can actually follow the force_stopped write', async () => {
    const { stream } = fourStates();
    stream.setStatus('open');
    await openStatusTab();
    // Wait for the per-mapping spec GETs to settle: only a resolved row has
    // any actions at all, so this is the barrier that matters here.
    expect(await screen.findAllByRole('button', { name: t.runtimeRestart })).toHaveLength(4);

    // There IS a process to stop here.
    expect(inRowWith('up-run').getByRole('button', { name: t.runtimeRestart })).toBeEnabled();

    // These three cannot report the transition the sequence waits for. The
    // action stays VISIBLE (hiding it would make an operator wonder whether
    // the portal forgot it, and the row's own state is the explanation) but
    // disabled, so the sequence can never be started from here.
    for (const model of ['up-stop', 'up-vram', 'up-perm']) {
      const row = inRowWith(model);
      expect(row.getByRole('button', { name: t.runtimeRestart })).toHaveAttribute(
        'aria-disabled',
        'true',
      );
      // Start is the action that does something on all three.
      expect(row.getByRole('button', { name: t.runtimeStart })).not.toHaveAttribute(
        'aria-disabled',
      );
    }
  });

  it('sends nothing when the disabled Restart on a pending_vram_unknown row is clicked', async () => {
    const { fakeApi, stream } = fourStates();
    stream.setStatus('open');
    await openStatusTab();
    expect(await screen.findAllByRole('button', { name: t.runtimeRestart })).toHaveLength(4);

    fireEvent.click(inRowWith('up-vram').getByRole('button', { name: t.runtimeRestart }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(fakeApi.putRuntimeSpec).not.toHaveBeenCalled();
    expect(screen.queryByText(t.runtimeRestartStopping)).not.toBeInTheDocument();
  });
});

describe('RuntimeAdminSection restart stream watermark (fix round 1, I2)', () => {
  // The sequence confirmed a STATE, never a TRANSITION: the moment the phase
  // flipped to `waiting` it tested whatever the last frame happened to say --
  // possibly a frame received before its own force_stopped PUT even landed.
  // Then it "completed", cleared the override, and reported success while
  // nothing had been restarted.
  it('does not complete off a `stopped` frame that predates its own force_stopped write', async () => {
    const spec = fullSpec();
    let landWrite: (updated: RuntimeSpec) => void = () => {};
    const write = new Promise<RuntimeSpec>((resolve) => {
      landWrite = resolve;
    });
    const { fakeApi, putSpecs, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
    });
    stream.setStatus('open');
    await openStatusTab();
    // Only the FIRST put is held open; the clear PUT (if it ever comes) goes
    // through the recording default implementation.
    fakeApi.putRuntimeSpec.mockImplementationOnce(() => write);

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(fakeApi.putRuntimeSpec).toHaveBeenCalledTimes(1));

    // A `stopped` frame arriving while the write is still in flight cannot be
    // a consequence of it -- the process is resting for some other reason
    // (a drain that was already running, an idle timeout).
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);

    await act(async () => {
      landWrite(fullSpec({ admin_state: 'force_stopped' }));
      // Two macrotask turns: enough for the awaited write's continuation, the
      // render it triggers, and the stream effect that runs after it. If the
      // sequence completes off the stale frame it has done so by now.
      await new Promise((resolve) => setTimeout(resolve, 0));
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(fakeApi.putRuntimeSpec).toHaveBeenCalledTimes(1);
    expect(putSpecs).toHaveLength(0);
    // ...and the sequence is still alive, still waiting.
    expect(screen.getByText(t.runtimeRestartStopping)).toBeInTheDocument();

    // Only a frame from strictly AFTER the write completes the sequence.
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    await waitFor(() => expect(fakeApi.putRuntimeSpec).toHaveBeenCalledTimes(2));
    expect(putSpecs).toHaveLength(1);
    expect(putSpecs[0].body).toEqual(expectedBody(spec, ''));
  });
});

describe('RuntimeAdminSection failing runtime report (fix round 1, I3)', () => {
  // `reportReady = !reportLoading && reportData !== null` collapsed two
  // different facts: useResource on error sets `error` and leaves
  // `data === null`, so a failed GET looked exactly like a pending one --
  // forever. Every write affordance on the WHOLE screen disappeared and the
  // matrix/limits tabs claimed to be loading indefinitely, with the only
  // signal a toast that scrolls away.
  it('names the third state, keeps writes off, and offers a retry that recovers', async () => {
    const { fakeApi } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      reportFailing: true,
    });

    expect(await screen.findByText(t.runtimeModeUnknown)).toBeInTheDocument();
    // Writes stay disabled -- that half was always right; it just has to say why.
    expect(screen.queryByRole('button', { name: t.runtimeSpecCreate })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimeSpecEditAction })).not.toBeInTheDocument();

    // And no tab pretends to still be loading.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeCoresidency }));
    expect(await screen.findByText(t.runtimeModeUnknownShort)).toBeInTheDocument();
    expect(screen.queryByText(t.loading)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLimits }));
    expect(await screen.findByText(t.runtimeModeUnknownShort)).toBeInTheDocument();
    expect(screen.queryByText(t.loading)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.save })).not.toBeInTheDocument();

    // The retry re-runs the GET, and the screen comes back.
    fireEvent.click(screen.getByRole('button', { name: t.resourceRetry }));
    await waitFor(() => expect(fakeApi.runtimeReport).toHaveBeenCalledTimes(2));
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
    expect(await screen.findByRole('button', { name: t.runtimeSpecCreate })).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeModeUnknown)).not.toBeInTheDocument();
  });

  it('offers no override actions on the status tab while the mode is unknown', async () => {
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1' })],
      reportFailing: true,
    });
    stream.setStatus('open');
    await openStatusTab();

    expect(await screen.findByText(t.runtimeModeUnknown)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
    expect(fakeApi.putRuntimeSpec).not.toHaveBeenCalled();
  });

  // Fix round 2, the forward-looking half of I3: the OTHER failure shape.
  // `useResource` never clears `data` on a failed fetch, so a report GET that
  // fails AFTER one succeeded leaves the previous payload in hand -- and
  // `data !== null` used to be tested before the error, reporting that as
  // `ready`. The stale payload must not decide whether this screen is writable.
  //
  // Driven here by a `server.id` change WITHOUT a remount, which is the
  // defensive case: task 22b established that a real server switch remounts
  // this component (`ServerList.tsx` keys `ApplicationSection` by server id),
  // so the trigger that reaches this state in place is the language switch --
  // exercised by the co-residency and GPU-budget siblings below. The name and
  // this comment used to assert the server switch as the reachable trigger,
  // which the correction had left standing (fix round 1, M10).
  it('treats a report GET that fails on a re-fetch as a failure, not as the last known mode', async () => {
    const { stream, rerenderWithServer } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
      reportFailsOnCall: 2,
    });
    stream.setStatus('open');
    await openStatusTab();
    // The first server resolved: writable, no banner.
    expect(await screen.findByRole('button', { name: t.runtimePinRunning })).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeModeUnknown)).not.toBeInTheDocument();

    rerenderWithServer('srv_other');
    await act(async () => {
      await Promise.resolve();
    });
    stream.push([makeStatus({ spec_id: 'spec_1', state: 'running' })]);

    expect(await screen.findByText(t.runtimeModeUnknown)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
    // And it must not read as "still loading" either.
    expect(screen.queryByText(t.loading)).not.toBeInTheDocument();
  });
});

describe('RuntimeAdminSection bounded override writes (fix round 1, M4)', () => {
  // api/transport.ts has no AbortController, so a PUT that never settles used
  // to leave `overrideBusy` / the restart's `clearing` phase set forever --
  // every action on every row disabled behind a "clearing…" chip, with no
  // escape but a page reload.
  it('releases the lock when an override PUT never settles', async () => {
    vi.useFakeTimers();
    try {
      const { fakeApi, stream } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: fullSpec() },
        statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
      });
      stream.setStatus('open');
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      fakeApi.putRuntimeSpec.mockImplementationOnce(() => new Promise<RuntimeSpec>(() => {}));
      fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
      await act(async () => {
        await Promise.resolve();
      });
      expect(screen.getByRole('button', { name: t.runtimePinRunning })).toHaveAttribute(
        'aria-disabled',
        'true',
      );

      await act(async () => {
        vi.advanceTimersByTime(OVERRIDE_WRITE_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeWriteTimeout)).toBeInTheDocument();
      expect(screen.getByRole('button', { name: t.runtimePinRunning })).not.toHaveAttribute(
        'aria-disabled',
      );
    } finally {
      vi.useRealTimers();
    }
  });

  it('releases the lock when the restart sequence’s clear PUT never settles', async () => {
    vi.useFakeTimers();
    try {
      const { fakeApi, stream } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: fullSpec() },
        statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
      });
      stream.setStatus('open');
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
      await act(async () => {
        await Promise.resolve();
      });
      // The clear PUT is the one that hangs.
      fakeApi.putRuntimeSpec.mockImplementationOnce(() => new Promise<RuntimeSpec>(() => {}));
      stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
      await act(async () => {
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeRestartClearing)).toBeInTheDocument();

      await act(async () => {
        vi.advanceTimersByTime(OVERRIDE_WRITE_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeRestartClearTimeout)).toBeInTheDocument();
      expect(screen.queryByText(t.runtimeRestartClearing)).not.toBeInTheDocument();
      expect(screen.getByRole('button', { name: t.runtimeClearOverride })).toBeEnabled();
    } finally {
      vi.useRealTimers();
    }
  });
});

describe('RuntimeAdminSection abandoned writes still refresh the cache (fix round 2, N1)', () => {
  // The run token (fix round 1, M4) correctly keeps the success toast and the
  // lock release behind it -- but it also gated `setSpecsById`, which is a
  // CACHE OF SERVER TRUTH. So a write abandoned by its watchdog that then
  // resolved left the row claiming the opposite of the facts: `admin_state:
  // ''`, i.e. Pin and Restart offered and NO Clear override, while the
  // server actually held force_stopped -- with the timeout notice at the same
  // time telling the operator that an override is in effect and must be
  // cleared by hand. The row pointed away from the only action that fixes it.
  it('refreshes the row after an abandoned override write later succeeds', async () => {
    vi.useFakeTimers();
    try {
      let landWrite: (updated: RuntimeSpec) => void = () => {};
      const write = new Promise<RuntimeSpec>((resolve) => {
        landWrite = resolve;
      });
      const { fakeApi, stream } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: fullSpec() },
        statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
      });
      stream.setStatus('open');
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      fakeApi.putRuntimeSpec.mockImplementationOnce(() => write);
      fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
      await act(async () => {
        await Promise.resolve();
      });

      // The watchdog gives the write up and says the outcome is unknown.
      await act(async () => {
        vi.advanceTimersByTime(OVERRIDE_WRITE_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeWriteTimeout)).toBeInTheDocument();

      // ...and THEN the PUT lands successfully. The server now holds
      // force_stopped.
      await act(async () => {
        landWrite(fullSpec({ admin_state: 'force_stopped' }));
        await Promise.resolve();
      });

      // Clear override is the only action that undoes it, and the notice just
      // told the operator to use it -- so the row has to offer it.
      expect(screen.getByRole('button', { name: t.runtimeClearOverride })).toBeInTheDocument();
      // And must no longer offer the write that already happened.
      expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
      // The user-visible halves stay abandoned: no success toast for a flow
      // the operator has already been told is over.
      expect(screen.queryByText(t.systemSaved)).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });
});

describe('RuntimeAdminSection restart state gate is re-asserted on click (fix round 2, N2)', () => {
  // The gate lived ONLY in the `disabled` prop, and the onClick closure
  // carries the row from the render that set it. Frames arrive ~1/s, so a
  // state change landing between that render's commit and the click's
  // dispatch let a `stopped` row start the sequence -- a force_stopped
  // override no `stopped` frame can ever clear, i.e. exactly the
  // admission-blocked model the gate exists to prevent.
  it('refuses a restart whose row went non-restartable between the render and the click', async () => {
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
    });
    stream.setStatus('open');
    await openStatusTab();
    const restartButton = await screen.findByRole('button', { name: t.runtimeRestart });
    expect(restartButton).toBeEnabled();

    // The race: the frame is in, the DOM is not yet.
    stream.pushUnflushed([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
    restartButton.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await act(async () => {
      await Promise.resolve();
    });

    // Nothing was written and no sequence is running.
    expect(fakeApi.putRuntimeSpec).not.toHaveBeenCalled();
    expect(screen.queryByText(t.runtimeRestartStopping)).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.runtimeRestart })).toHaveAttribute(
      'aria-disabled',
      'true',
    );
  });

  // A greyed-out Restart with no explanation is the RESTING state of a healthy
  // row: a successful restart ends `stopped`, where Restart is disabled. So
  // every operator meets it, and it has to say why.
  it('explains on hover why Restart is disabled on a stopped row', async () => {
    const { stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'stopped' })],
    });
    stream.setStatus('open');
    await openStatusTab();
    const restartButton = await screen.findByRole('button', { name: t.runtimeRestart });
    expect(restartButton).toHaveAttribute('aria-disabled', 'true');
    // The button directly: aria-disabled (not the inert `disabled` attribute)
    // leaves it pointer-interactive, so the Tooltip fires on it.
    fireEvent.mouseOver(restartButton);
    expect(await screen.findByRole('tooltip')).toHaveTextContent(t.runtimeRestartUnavailable);
  });
});

describe('RuntimeAdminSection restart gate reads every instance of the spec (#340)', () => {
  // The wait needs every instance row `stopped`, so the gate has to cover
  // them all: a protected sibling (min_instances 2 keeps instance 1 up)
  // resting at not_permitted has no process for force_stopped to drain and
  // would never turn `stopped`, so a restart from the running instance-0 row
  // would time out and leave the model admission-blocked behind force_stopped.
  it('disables Restart on a running row while a sibling rests where force_stopped cannot move it', async () => {
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: fullSpec({ replicable: true, min_instances: 2, listen_port: 0 }),
      },
      statusRows: [
        makeStatus({ spec_id: 'spec_1', state: 'running' }),
        makeStatus({ spec_id: 'spec_1', instance: 1, model: 'm#1', state: 'not_permitted' }),
      ],
    });
    stream.setStatus('open');
    await openStatusTab();
    const restartButton = await screen.findByRole('button', { name: t.runtimeRestart });
    expect(restartButton).toHaveAttribute('aria-disabled', 'true');
    fireEvent.mouseOver(restartButton);
    expect(await screen.findByRole('tooltip')).toHaveTextContent(
      t.runtimeRestartUnavailableInstance,
    );
    restartButton.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(fakeApi.putRuntimeSpec).not.toHaveBeenCalled();
  });
});

describe('RuntimeAdminSection unmount guard (fix round 1)', () => {
  // The existing unmount test tears the ToastProvider down along with the
  // section, so "no success toast" would pass even with the guard removed.
  // Hoisting the provider ABOVE the unmounted subtree observes the component's
  // own mounted-guard directly.
  it('pushes no success toast when the override PUT resolves after the section alone unmounts', async () => {
    let landWrite: (updated: RuntimeSpec) => void = () => {};
    const write = new Promise<RuntimeSpec>((resolve) => {
      landWrite = resolve;
    });
    const { fakeApi, stream, detachSection } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
    });
    stream.setStatus('open');
    await openStatusTab();
    fakeApi.putRuntimeSpec.mockImplementationOnce(() => write);
    fireEvent.click(await screen.findByRole('button', { name: t.runtimePinRunning }));
    await waitFor(() => expect(fakeApi.putRuntimeSpec).toHaveBeenCalledTimes(1));

    detachSection();
    await act(async () => {
      landWrite(fullSpec({ admin_state: 'force_stopped' }));
      await Promise.resolve();
    });
    // The ToastProvider is still mounted and would happily render this.
    expect(screen.queryByText(t.systemSaved)).not.toBeInTheDocument();
  });
});

describe('RuntimeAdminSection status row identity (fix round 1, accepted design change)', () => {
  // The gateway model name is the only name that appears anywhere else in the
  // portal -- and area 1 of this same screen joins to this table by spec_id
  // while labelling its rows with it. So the gateway name is the primary
  // label here too; the agent-reported upstream name stays visible beneath it
  // rather than being replaced, because a disagreement between the two is a
  // genuine fact worth seeing.
  it('shows the gateway model name first, with the agent-reported name beneath it', async () => {
    const { stream } = renderSection({
      mappings: [
        makeMapping({
          id: 'map_1',
          gateway_model_name: 'Gateway-Alpha',
          app_model_name: 'up-alpha',
        }),
      ],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', model: 'up-alpha' })],
    });
    stream.setStatus('open');
    await openStatusTab();

    expect(await screen.findByText('Gateway-Alpha')).toBeInTheDocument();
    expect(screen.getByText('up-alpha', { exact: false })).toBeInTheDocument();
    // Same name on both sides -> nothing to warn about.
    expect(screen.queryByTitle(t.runtimeStatusNameMismatch)).not.toBeInTheDocument();
  });

  it('marks a row where the agent reports a different model name than the mapping', async () => {
    const { stream } = renderSection({
      mappings: [
        makeMapping({
          id: 'map_1',
          gateway_model_name: 'Gateway-Alpha',
          app_model_name: 'up-alpha',
        }),
      ],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', model: 'something-else' })],
    });
    stream.setStatus('open');
    await openStatusTab();

    expect(await screen.findByText('Gateway-Alpha')).toBeInTheDocument();
    expect(screen.getByTitle(t.runtimeStatusNameMismatch)).toBeInTheDocument();
  });

  // The status stream is SERVER-scoped while the spec/mapping join is
  // APPLICATION-scoped, so a row can arrive that this application's mappings
  // cannot resolve: a spec deleted here while the agent still reports it until
  // its next config sync, or a snapshot landing before every per-mapping spec
  // GET has settled. (A second `server_agent` application on one server is no
  // longer among the causes -- the portal refuses it on create and on retype,
  // and migration 68 indexes it; see the fallback's own comment in
  // RuntimeAdminSection.tsx.) An empty actions cell with no explanation would
  // make the override feature look broken.
  it('says so when a row cannot be resolved to a mapping of this application', async () => {
    const { stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Gateway-Alpha' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_from_another_app', model: 'orphan' })],
    });
    stream.setStatus('open');
    await openStatusTab();

    expect(await screen.findByText(t.runtimeStatusUnresolvedShort)).toBeInTheDocument();
    expect(screen.getByText('orphan')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
  });
});

describe('RuntimeAdminSection feature-mismatch vs. never-reported (fix round 1, M8)', () => {
  // The backend yields `[]` features when there is no telemetry row at all,
  // so a server whose agent has never connected was told to UPDATE its agent,
  // with "Agent version: —". `server.agent_status` separates the two facts and
  // was already in props.
  it('tells a server whose agent never reported to install/connect it, not to update it', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, id: 'spec_1', mapping_id: 'map_1' }),
      },
      report: makeReport({ agent_version: '', agent_features: [] }),
    });

    expect(await screen.findByText(t.runtimeAgentNeverReported)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeFeatureMismatch)).not.toBeInTheDocument();
  });
});

// ===========================================================================
// Task 22b, Batch C -- the deferred items.
// ===========================================================================

// C1: the co-residency resource had only "pending". A permanently failed pairs
// GET left the tab saying "Laden…" for as long as the page stayed open, with
// no retry (the resource's `reload()` was not even destructured) and no way to
// tell it from a slow one.
describe('RuntimeAdminSection failing co-residency GET (task 22b, C1)', () => {
  function threeMappings() {
    return [
      makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' }),
      makeMapping({ id: 'map_2', gateway_model_name: 'Bravo' }),
      makeMapping({ id: 'map_3', gateway_model_name: 'Charlie' }),
    ];
  }

  it('names the failure, writes nothing, and offers a retry that recovers', async () => {
    const { fakeApi } = renderSection({
      mappings: threeMappings(),
      coresidencyFailing: true,
    });

    fireEvent.click(await screen.findByText(t.runtimeCoresidency));
    expect(await screen.findByText(t.runtimeCoresidencyUnavailable)).toBeInTheDocument();
    // Not "still loading" -- that was the whole defect.
    expect(screen.queryByText(t.loading)).not.toBeInTheDocument();
    // And the write gating is untouched: nothing clickable, so nothing can PUT
    // a full-replace document built from pairs we never loaded.
    expect(screen.queryByRole('option')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.coresidencyModeOptIn })).not.toBeInTheDocument();
    expect(fakeApi.putRuntimeCoresidency).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole('button', { name: t.resourceRetry }));
    await waitFor(() => expect(fakeApi.runtimeCoresidency).toHaveBeenCalledTimes(2));
    expect(await screen.findByRole('option', { name: /Charlie/ })).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeCoresidencyUnavailable)).not.toBeInTheDocument();
  });

  // The OTHER failure shape, and the one that is a write hazard rather than
  // only a rendering one: `!loading && data !== null` reports a failed RELOAD
  // as ready, so the editor stayed rendered and EDITABLE off pairs we had just
  // failed to refresh -- and an edit PUTs the complete replacement document,
  // silently deleting whatever another admin added meanwhile. Reachable with
  // the component mounted through the language switch, since `t` is a dep of
  // every loader here.
  it('stops accepting edits when a RELOAD fails over an existing document', async () => {
    const en = messages.en;
    const { fakeApi, rerenderWithLocale } = renderSection({
      mappings: threeMappings(),
      coresidency: { mode: 'opt_out', pairs: [{ a: 'map_1', b: 'map_2', verdict: 'forbid' }] },
      coresidencyFailsOnCall: 2,
    });

    fireEvent.click(await screen.findByText(t.runtimeCoresidency));
    // Loaded and live to begin with.
    expect(await screen.findByRole('option', { name: /Charlie/ })).toBeInTheDocument();

    rerenderWithLocale(en);
    await waitFor(() => expect(fakeApi.runtimeCoresidency).toHaveBeenCalledTimes(2));

    // The STALE text, not the hard-failure one (fix round 1, M7): the document
    // was loaded and is still in hand, so "could not be loaded" is false --
    // what failed is the refresh, and that is what hides the editor.
    expect(await screen.findByText(en.runtimeCoresidencyStale)).toBeInTheDocument();
    expect(screen.queryByText(en.runtimeCoresidencyUnavailable)).not.toBeInTheDocument();
    expect(screen.queryByRole('option')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: en.coresidencyModeOptIn })).not.toBeInTheDocument();
    expect(fakeApi.putRuntimeCoresidency).not.toHaveBeenCalled();
  });
});

// C1: the GPU-budgets resource, same two shapes.
describe('RuntimeAdminSection failing GPU-budgets GET (task 22b, C1)', () => {
  it('names the failure, offers no Save, and offers a retry that recovers', async () => {
    const { fakeApi } = renderSection({ gpuBudgetsFailing: true });

    fireEvent.click(await screen.findByText(t.runtimeLimits));
    expect(await screen.findByText(t.runtimeBudgetsUnavailable)).toBeInTheDocument();
    expect(screen.queryByText(t.loading)).not.toBeInTheDocument();
    // Task 21's Critical stays closed: no form at all, so no write.
    expect(screen.queryByRole('button', { name: t.save })).not.toBeInTheDocument();
    expect(screen.queryByLabelText(t.runtimeMaxProcesses)).not.toBeInTheDocument();
    expect(fakeApi.putGpuBudgets).not.toHaveBeenCalled();
    expect(fakeApi.updateServer).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole('button', { name: t.resourceRetry }));
    await waitFor(() => expect(fakeApi.gpuBudgets).toHaveBeenCalledTimes(2));
    expect(await screen.findByLabelText(t.runtimeMaxProcesses)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeBudgetsUnavailable)).not.toBeInTheDocument();
  });

  // The write hazard, one degree worse than the co-residency one: on a failed
  // RELOAD `budgetRows` still holds the values from BEFORE it (the re-seed
  // effect returns early while `data` is unchanged), so the looser gate left a
  // fully populated form on screen whose Save would have PUT those values as
  // the COMPLETE replacement set, with the failure invisible.
  it('hides the Save form when a RELOAD fails over an existing budget list', async () => {
    const en = messages.en;
    const { fakeApi, rerenderWithLocale } = renderSection({
      gpuBudgets: [
        { vendor: '', index: 0, budget_mb: 40000, expected_uuid: '', expected_name: '' },
      ],
      gpuBudgetsFailsOnCall: 2,
      runtimeMaxProcesses: 2,
    });

    fireEvent.click(await screen.findByText(t.runtimeLimits));
    const budgetField = await screen.findByLabelText(t.runtimeGpuBudget);
    expect((budgetField as HTMLInputElement).value).toBe('40000');

    rerenderWithLocale(en);
    await waitFor(() => expect(fakeApi.gpuBudgets).toHaveBeenCalledTimes(2));

    // Same correction as the co-residency sibling (fix round 1, M7).
    expect(await screen.findByText(en.runtimeBudgetsStale)).toBeInTheDocument();
    expect(screen.queryByText(en.runtimeBudgetsUnavailable)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: en.save })).not.toBeInTheDocument();
    expect(screen.queryByLabelText(en.runtimeGpuBudget)).not.toBeInTheDocument();
    expect(fakeApi.putGpuBudgets).not.toHaveBeenCalled();
  });
});

// C1 / task 22's N3: `specsSettled` required `mappingsData !== null`, so a
// failed mappings GET left it false forever -- every live-status row
// unresolvable, its actions cell blank AND its `Unmatched` chip suppressed,
// which is the silent blank the chip exists to prevent, reached through a
// different failed GET. The mappings feed all four tabs, so the state is named
// screen-wide.
describe('RuntimeAdminSection failing mappings GET (task 22b, C1 / N3)', () => {
  it('names the failure above the tab strip instead of blanking the status rows', async () => {
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
      mappingsFailing: true,
    });
    stream.setStatus('open');

    expect(await screen.findByText(t.runtimeMappingsUnavailable)).toBeInTheDocument();
    // The specs list no longer claims to be loading either.
    expect(screen.queryByText(t.loading)).not.toBeInTheDocument();

    // Still named on the status tab -- the tab where the consequence lands.
    await openStatusTab();
    expect(screen.getByText(t.runtimeMappingsUnavailable)).toBeInTheDocument();

    // The retry recovers the whole join: the row resolves to its gateway model
    // name and its overrides come back.
    fireEvent.click(screen.getByRole('button', { name: t.resourceRetry }));
    await waitFor(() => expect(fakeApi.mappings).toHaveBeenCalledTimes(2));
    expect(await screen.findByText('gw-model')).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeMappingsUnavailable)).not.toBeInTheDocument();
    expect(await screen.findByRole('button', { name: t.runtimePinRunning })).toBeInTheDocument();
  });
});

// C7: the restart notices rendered inside the status tab only. The sequence is
// bounded at 120 s and every notice tells the operator to go and clear an
// override on ANOTHER tab, so switching tabs mid-sequence -- likely, not
// exotic -- made the one message you must not miss disappear.
describe('RuntimeAdminSection restart notices are screen-wide (task 22b, C7)', () => {
  it('keeps a restart timeout notice visible after switching tabs', async () => {
    vi.useFakeTimers();
    try {
      const { stream } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: fullSpec() },
        statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
      });
      stream.setStatus('open');
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
      await act(async () => {
        await Promise.resolve();
      });
      // The awaited `stopped` never arrives.
      await act(async () => {
        vi.advanceTimersByTime(RESTART_STOP_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeRestartTimeout)).toBeInTheDocument();

      // The notice says to check the "Runtime specs" tab -- so it has to still
      // be there once the operator does exactly that.
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
      expect(screen.getByText(t.runtimeRestartTimeout)).toBeInTheDocument();
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLimits }));
      expect(screen.getByText(t.runtimeRestartTimeout)).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });
});

// C6, first item: hoisting `setSpecsById` above the run token (fix round 2, N1)
// was right -- the bug it fixed was reachable on EVERY timeout -- but it left
// ARRIVAL ORDER deciding the cache when two writes to the same mapping
// overlap, because `RuntimeSpec` carries no version/etag.
describe('RuntimeAdminSection overlapping writes to one mapping (task 22b, C6)', () => {
  it('ignores an abandoned write that resolves after a later write to the same mapping', async () => {
    vi.useFakeTimers();
    try {
      let landFirst: (updated: RuntimeSpec) => void = () => {};
      const first = new Promise<RuntimeSpec>((resolve) => {
        landFirst = resolve;
      });
      const { fakeApi, stream } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: fullSpec() },
        statusRows: [makeStatus({ spec_id: 'spec_1', state: 'stopped' })],
      });
      stream.setStatus('open');
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));

      // Write A: Pin as stopped (force_stopped), and it hangs past its watchdog.
      fakeApi.putRuntimeSpec.mockImplementationOnce(() => first);
      fireEvent.click(screen.getByRole('button', { name: t.runtimePinStopped }));
      await act(async () => {
        await Promise.resolve();
      });
      await act(async () => {
        vi.advanceTimersByTime(OVERRIDE_WRITE_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeWriteTimeout)).toBeInTheDocument();

      // Write B on the SAME mapping, issued after A was given up on, once the
      // model runs: Pin as running, and it resolves normally. The server now
      // holds force_running.
      stream.push([makeStatus({ spec_id: 'spec_1', state: 'running' })]);
      fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });
      expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
      expect(screen.getByRole('button', { name: t.runtimeClearOverride })).toBeInTheDocument();

      // The model stops (an idle unload, say): under B's force_running the
      // row's Start is usable, under A's force_stopped it would be refused.
      stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
      expect(screen.getByRole('button', { name: t.runtimeStart })).not.toHaveAttribute(
        'aria-disabled',
      );

      // ...and only THEN does A land. Its payload is older than B's and must
      // not become the cache: the row would refuse Start as pinned stopped,
      // which the server no longer holds.
      await act(async () => {
        landFirst(fullSpec({ admin_state: 'force_stopped' }));
        await Promise.resolve();
      });

      expect(screen.getByRole('button', { name: t.runtimeStart })).not.toHaveAttribute(
        'aria-disabled',
      );
      expect(screen.getByRole('button', { name: t.runtimeStart })).not.toHaveAccessibleDescription(
        t.runtimeStartForceStopped,
      );
    } finally {
      vi.useRealTimers();
    }
  });
});

// C6, third item: `finishRestart` got the same N1 hoist as its two siblings but
// no dedicated red/green pair -- it was justified by verified code-shape
// symmetry alone. This is that pair.
describe('RuntimeAdminSection abandoned clear write refreshes the cache (task 22b, C6)', () => {
  it('refreshes the row after an abandoned restart-clear write later succeeds', async () => {
    vi.useFakeTimers();
    try {
      let landClear: (updated: RuntimeSpec) => void = () => {};
      const clearWrite = new Promise<RuntimeSpec>((resolve) => {
        landClear = resolve;
      });
      const { fakeApi, stream } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: fullSpec() },
        statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
      });
      stream.setStatus('open');
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
      await act(async () => {
        await Promise.resolve();
      });
      // The CLEAR half is the one that hangs.
      fakeApi.putRuntimeSpec.mockImplementationOnce(() => clearWrite);
      stream.push([makeStatus({ spec_id: 'spec_1', state: 'stopped' })]);
      await act(async () => {
        await Promise.resolve();
      });
      await act(async () => {
        vi.advanceTimersByTime(OVERRIDE_WRITE_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeRestartClearTimeout)).toBeInTheDocument();

      // ...and then it lands: the server holds admin_state '' again.
      await act(async () => {
        landClear(fullSpec({ admin_state: '' }));
        await Promise.resolve();
      });

      // The cache has to follow, or the row keeps offering a Clear override
      // that is already cleared and keeps hiding the Restart that is available
      // again -- while the notice tells the operator to go and clear it by hand.
      expect(
        screen.queryByRole('button', { name: t.runtimeClearOverride }),
      ).not.toBeInTheDocument();
      expect(screen.getByRole('button', { name: t.runtimeRestart })).toBeInTheDocument();
      // The user-visible half stays abandoned.
      expect(screen.queryByText(t.systemSaved)).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });
});

// C5 (PRE-EXISTING): `addGpuRow`/`addBudgetRow` keep the auto-PROPOSED index
// clear of collisions, but an operator can retype a row's index onto another
// row's. Both backend writes refuse a duplicate outright (checked in
// portal/service_runtime.go -- neither dedupes, so no filled-in row is ever
// silently discarded), but with a message that names neither the field nor the
// reason, after a round trip.
describe('RuntimeAdminSection duplicate GPU index (task 22b, C5)', () => {
  it('refuses a spec whose two GPU rows share an index, naming the index, before any write', async () => {
    const { putSpecs, created } = renderSection();

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
    // addGpuRow proposed 0 and 1; retype the second onto the first.
    fireEvent.change(
      screen.getByLabelText(`${t.runtimeSpecGpuIndex}`, { selector: '#runtime-spec-gpu-index-1' }),
      {
        target: { value: '0' },
      },
    );
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    expect(await screen.findByText(`${t.runtimeGpuIndexDuplicate}: GPU 0`)).toBeInTheDocument();
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  it('refuses a GPU-budget save whose two rows share an index, before any write', async () => {
    const { fakeApi, putBudgets } = renderSection({
      gpuBudgets: [
        { vendor: '', index: 0, budget_mb: 10000, expected_uuid: '', expected_name: '' },
        { vendor: '', index: 1, budget_mb: 20000, expected_uuid: '', expected_name: '' },
      ],
    });

    fireEvent.click(await screen.findByText(t.runtimeLimits));
    await screen.findByLabelText(`${t.runtimeSpecGpuIndex}`, {
      selector: '#runtime-budget-index-0',
    });
    fireEvent.change(
      screen.getByLabelText(`${t.runtimeSpecGpuIndex}`, {
        selector: '#runtime-budget-index-1',
      }),
      { target: { value: '0' } },
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    expect(await screen.findByText(`${t.runtimeGpuIndexDuplicate}: GPU 0`)).toBeInTheDocument();
    expect(putBudgets).toHaveLength(0);
    expect(fakeApi.putGpuBudgets).not.toHaveBeenCalled();
    expect(fakeApi.updateServer).not.toHaveBeenCalled();
  });
});

// C4: `parseArgsText` pops ONE trailing blank line so an accidental Enter is
// not saved as a new empty argument -- a trade-off a task-20 finding asked
// for, and the right one. The cost is that a genuinely empty TRAILING argument
// collapses on a no-op re-save, and that branch had no test, which made a
// deliberate trade-off look like a bug waiting to be "fixed".
describe('RuntimeAdminSection trailing empty argument (task 22b, C4)', () => {
  it('drops a trailing empty argument on a no-op re-save, while keeping an internal one', async () => {
    const spec = makeSpec({
      configured: true,
      mapping_id: 'map_1',
      binary: '/usr/bin/llama-server',
      // One empty arg in the MIDDLE (preserved) and one at the END (collapsed).
      args: ['--foo', '', '--bar', ''],
    });
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
    });

    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    // The internal blank survives; the trailing one is indistinguishable from
    // the textarea artifact the pop exists to swallow, so it does not.
    expect(putSpecs[0].body.args).toEqual(['--foo', '', '--bar']);
  });
});

// ===========================================================================
// Task 22b, batch C -- fix round 1
// ===========================================================================

// C1: the per-mapping write ticket compared the resolving write against the
// last ISSUED ticket, so ANY later write burned the comparison even when it
// wrote nothing. A later write that FAILS therefore discarded an earlier
// abandoned-but-successful one permanently -- which is exactly the N1 defect
// fix round 2 closed, reached through the fix for C6. Four of the five review
// lenses found this independently.
describe('RuntimeAdminSection ticket compares against the last COMMITTED write (fix round 1, C1)', () => {
  it('still lands an abandoned override write when the LATER write to the same mapping failed', async () => {
    let landFirst: (updated: RuntimeSpec) => void = () => {};
    const first = new Promise<RuntimeSpec>((resolve) => {
      landFirst = resolve;
    });
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
    });
    stream.setStatus('open');
    await act(async () => {
      await Promise.resolve();
    });
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
    // Wait for the row's override actions to exist (see `waitForEnabledButton`)
    // BEFORE the fake clock goes in, because that wait cannot happen after it:
    // `@testing-library/react`'s `asyncWrapper` ends every async query with
    // `await new Promise(r => setTimeout(r, 0))` and only pumps the clock when
    // `jestFakeTimersAreEnabled()` -- which tests for a `jest` global Vitest
    // does not define. Under `vi.useFakeTimers()` that `setTimeout` is faked
    // and never fires, so `waitFor`/`findBy*` hang for the whole 5 s test
    // timeout even when their condition ALREADY holds (measured: 5.01 s at
    // every slowness step, including 0). Hence real timers here, fake ones
    // below.
    await waitForEnabledButton(t.runtimePinRunning);

    // From here the fake clock, for the 30 s override watchdog. Late enough to
    // be free: the only two timers this component arms are that watchdog and
    // the restart deadline, and both are armed by a click, never at mount.
    vi.useFakeTimers();
    try {
      // Write A: Pin as running (force_running), hangs past its 30 s
      // watchdog. The row unlocks and the operator is told the outcome is
      // unknown.
      fakeApi.putRuntimeSpec.mockImplementationOnce(() => first);
      fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
      await act(async () => {
        await Promise.resolve();
      });
      await act(async () => {
        vi.advanceTimersByTime(OVERRIDE_WRITE_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeWriteTimeout)).toBeInTheDocument();

      // Write B: the retry, on the same mapping -- and it REJECTS, so it never
      // writes the cache. It must not burn A's right to commit.
      //
      // This second click needs no gate of its own, and could not have one
      // (fake timers, see above). The spec is cached from here on, so the
      // action cannot go absent again, and the only thing that could still
      // disable it is `overrideBusy` -- which the watchdog clears in the SAME
      // commit that shows the notice the line above just asserted.
      fakeApi.putRuntimeSpec.mockImplementationOnce(() =>
        Promise.reject(new Error('write B failed')),
      );
      fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
        await Promise.resolve();
      });

      // ...and only now does A land, having actually stored force_running.
      await act(async () => {
        landFirst(fullSpec({ admin_state: 'force_running' }));
        await Promise.resolve();
        await Promise.resolve();
      });

      // The row has to follow the server, or it offers Pin / Restart and NO
      // Clear override for the override the server now holds -- with the
      // write-timeout notice on screen telling the operator to clear by hand
      // an override the row denies exists.
      expect(screen.getByRole('button', { name: t.runtimeClearOverride })).toBeInTheDocument();
      expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
      // The user-visible half stays abandoned: no success toast for a write the
      // operator was already told had been given up on.
      expect(screen.queryByText(t.systemSaved)).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  // A door that needs no watchdog at all, because `overrideBusy` does not
  // disable the specs tab's row actions (`rowActions` gates only on
  // `loadingEditFor`): a spec DELETE that fails burns a ticket without
  // committing, and here the override's run token was never bumped either --
  // so the operator sees a "saved" toast for a write the row then denies
  // happened.
  it('still lands an in-flight override write when a later spec DELETE failed', async () => {
    let landOverride: (updated: RuntimeSpec) => void = () => {};
    const override = new Promise<RuntimeSpec>((resolve) => {
      landOverride = resolve;
    });
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
    });
    stream.setStatus('open');
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));

    fakeApi.putRuntimeSpec.mockImplementationOnce(() => override);
    // `findByText('gw-model')` above answers for the MAPPINGS list, not for
    // this row's per-row spec GET -- and the override actions are rendered
    // only once that GET has landed. Measured without this gate: 4/5 runs
    // failed with `Unable to find ... "Stopp erzwingen"` at slowness step 5.
    await waitForEnabledButton(t.runtimePinRunning);
    fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
    await act(async () => {
      await Promise.resolve();
    });

    // The specs tab stays reachable while that PUT is outstanding. Delete the
    // spec -- and the delete fails, so it writes nothing.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
    fakeApi.deleteRuntimeSpec.mockImplementationOnce(() =>
      Promise.reject(new Error('delete failed')),
    );
    // Same shared-label hazard as the spec-delete test above: wait for the
    // settled, enabled control rather than for the name alone.
    await waitForEnabledButton(t.runtimeSpecDelete);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecDelete }));
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.runtimeSpecDelete }),
    );
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });
    // A failed delete leaves the confirm dialog open (`setConfirmingDeleteId('')`
    // is only reached on success), and an open modal aria-hides the tab strip.
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.mappingCancel }),
    );
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());

    // Now the override write lands. Its run token was never bumped, so it
    // toasts success -- and the row must agree with that toast.
    await act(async () => {
      landOverride(fullSpec({ admin_state: 'force_running' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
    expect(screen.getByRole('button', { name: t.runtimeClearOverride })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
  });
});

// C2: `openEdit` wrote `specsById` straight from its GET, with no ticket. That
// GET is issued from the specs tab while nothing locks the status tab, so a
// slow one lands AFTER a successful override write and overwrites the entry
// with its pre-PUT snapshot -- and nothing re-fetches on the way back
// (`loadedIdsRef` blocks the lazy loader), so the poison is permanent.
describe('RuntimeAdminSection openEdit GET takes a ticket (fix round 1, C2)', () => {
  it('does not let a slow Edit GET overwrite a newer override write', async () => {
    let landGet: (spec: RuntimeSpec) => void = () => {};
    const slowGet = new Promise<RuntimeSpec>((resolve) => {
      landGet = resolve;
    });
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
    });
    stream.setStatus('open');
    await screen.findByText('gw-model');
    await act(async () => {
      await Promise.resolve();
    });

    // The lazy per-mapping GET has settled; THIS one -- the Edit GET -- is slow.
    fakeApi.runtimeSpec.mockImplementationOnce(() => slowGet);
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await act(async () => {
      await Promise.resolve();
    });
    // Still on the list: `specMode` only flips once the GET resolves, so
    // nothing on this screen is locked.
    expect(screen.queryByLabelText(t.runtimeSpecBinary)).not.toBeInTheDocument();

    // The operator switches to the live-status tab and forces the model down.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
    // Same gate as the two tests above. This one is only INCIDENTALLY safe --
    // the lazy GET is meant to have settled by here (it is the Edit GET that
    // is slow in this test), and it usually has; measured without the gate,
    // 1/5 runs still failed with `Unable to find ... "Stopp erzwingen"` at
    // slowness step 5. "Usually" is what this whole change is about.
    await waitForEnabledButton(t.runtimePinRunning);
    fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(screen.getByRole('button', { name: t.runtimeClearOverride })).toBeInTheDocument();

    // ...and only NOW the Edit GET lands, carrying its pre-PUT snapshot.
    await act(async () => {
      landGet(fullSpec({ admin_state: '' }));
      await Promise.resolve();
    });

    // The form opened and hydrated from that snapshot -- which is right, it is
    // the document this form will PUT back. Back out of it.
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));

    // The CACHE, though, must still hold the override the server actually has.
    expect(screen.getByRole('button', { name: t.runtimeClearOverride })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
  });
});

// F1: C2 gave the READ a snapshot, but of the ISSUE counter -- which only sees
// writes STARTED after the read started. So it caught exactly one of the two
// orderings this GET has with an override write, and the OTHER one is reached
// by the same two ordinary clicks, no watchdog and no fake timers needed: the
// write goes first, so `issued` has ALREADY moved when the read snapshots it,
// the write commits inside the read's window, and the returning snapshot still
// compares equal and goes in over it. Snapshotting the COMMIT counter refuses
// that -- and, being advanced only by writes that actually wrote, it also stops
// a write that committed NOTHING from discarding a read.
describe('RuntimeAdminSection spec reads snapshot the COMMIT order (fix round 2, F1)', () => {
  it('refuses an Edit GET issued while an override write was already in flight', async () => {
    let landPut: (updated: RuntimeSpec) => void = () => {};
    const put = new Promise<RuntimeSpec>((resolve) => {
      landPut = resolve;
    });
    let landGet: (spec: RuntimeSpec) => void = () => {};
    const slowGet = new Promise<RuntimeSpec>((resolve) => {
      landGet = resolve;
    });
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
    });
    stream.setStatus('open');
    await screen.findByText('gw-model');
    await act(async () => {
      await Promise.resolve();
    });

    // 1. Pin. Its ticket is ISSUED and the PUT is outstanding, so
    //    `overrideBusy` locks the status table -- and only the status table.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
    fakeApi.putRuntimeSpec.mockImplementationOnce(() => put);
    fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
    await act(async () => {
      await Promise.resolve();
    });

    // 2. The tab strip is never disabled, so the operator goes back to the
    //    specs tab and hits Edit (`rowActions` gates only on `loadingEditFor`).
    //    This read starts AFTER the write's ticket was issued -- the ordering
    //    an issue-order snapshot cannot see.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
    fakeApi.runtimeSpec.mockImplementationOnce(() => slowGet);
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await act(async () => {
      await Promise.resolve();
    });

    // 3. The PUT resolves FIRST: the server has stored force_stopped and the
    //    cache now says so.
    await act(async () => {
      landPut(fullSpec({ admin_state: 'force_stopped' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    // 4. ...and only NOW the GET lands, carrying its pre-PUT snapshot.
    await act(async () => {
      landGet(fullSpec({ admin_state: '' }));
      await Promise.resolve();
    });

    // The FORM still hydrates from that snapshot -- it is the document this
    // form would PUT back, which C2's own comment insists on. Back out of it;
    // nothing re-fetches on the way (`loadedIdsRef` blocks the lazy loader), so
    // whatever the cache holds now is what it holds for the rest of the mount.
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));

    // The CACHE must still hold what the server acknowledged. Otherwise the row
    // offers Pin on an already-pinned model and denies the Clear
    // override that is the only way out of it.
    expect(screen.getByRole('button', { name: t.runtimeClearOverride })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
  });

  // The other half of the same one-word change, and the mirror of C1 for
  // READS: a write that FAILED wrote nothing, so it must not cost this mapping
  // the read that overlapped it. `commitSpecRead` compares the COMMIT counter
  // at landing time; compared against the ISSUE counter it would see the failed
  // write's ticket and throw the payload away.
  //
  // This used to be driven through a mapping delete on a row whose lazy spec
  // GET was still in flight -- the route task 22b's delete gate deliberately
  // CLOSED, because a Delete on a row whose spec state is unknown is exactly
  // what must not reach an endpoint (see the delete-gate suite below). The
  // failing write is therefore an override PUT, which is still reachable on a
  // row that HAS a cached spec, and the read is the Edit GET: it starts before
  // the write's ticket is issued, so a correct `seen` still matches at landing.
  it('keeps an Edit read that a FAILED override write overlapped', async () => {
    let landGet: (spec: RuntimeSpec) => void = () => {};
    const slowGet = new Promise<RuntimeSpec>((resolve) => {
      landGet = resolve;
    });
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
    });
    stream.setStatus('open');
    await screen.findByText('gw-model');
    await act(async () => {
      await Promise.resolve();
    });

    // The lazy per-mapping GET has settled; THIS one -- the Edit GET -- hangs.
    // It snapshots the counters while nothing has been written at all.
    fakeApi.runtimeSpec.mockImplementationOnce(() => slowGet);
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await act(async () => {
      await Promise.resolve();
    });

    // Now a write takes a ticket for the same mapping and FAILS, so it commits
    // nothing -- the issue counter has moved, the commit counter has not.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
    fakeApi.putRuntimeSpec.mockImplementationOnce(() =>
      Promise.reject(new Error('override failed')),
    );
    fireEvent.click(screen.getByRole('button', { name: t.runtimePinRunning }));
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });
    // Nothing was stored, so nothing about the row may have changed.
    expect(screen.queryByRole('button', { name: t.runtimeClearOverride })).not.toBeInTheDocument();

    // ...and only NOW the Edit GET lands, carrying an override a SECOND admin
    // put in place. It is the freshest thing anyone has said about this spec.
    await act(async () => {
      landGet(fullSpec({ admin_state: 'force_running' }));
      await Promise.resolve();
    });
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));

    // It has to be kept. Discarded, it is discarded for good -- `loadedIdsRef`
    // already holds this id and never retries -- and the row would then deny
    // the Clear override that is the only way out of a force_running.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
    expect(screen.getByRole('button', { name: t.runtimeClearOverride })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
  });
});

// C3: `submitCreate` pre-seeds `loadedIdsRef` so the new mapping is not
// re-fetched, but nothing ever added it to `specLoadSettled` -- whose only
// writer is the lazy loader's `finally`, which the pre-seed skips. So
// `specsSettled` was false for the rest of the mount and the `Unmatched` chip
// vanished from every genuinely unresolved row: the reported name with a blank
// actions cell and no marker, which is the two-states-look-identical case the
// chip exists to remove.
describe('RuntimeAdminSection specsSettled survives a create (fix round 1, C3)', () => {
  it('keeps the Unmatched chip on an unresolved row after a mapping is created', async () => {
    const { created } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [makeStatus({ spec_id: 'spec_orphan', model: 'orphan-model' })],
    });
    await openStatusTab();
    // Baseline: once every per-mapping spec GET has settled, the orphan row is
    // named as unmatched.
    expect(await screen.findByText(t.runtimeStatusUnresolvedShort)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(created).toHaveLength(1));
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });

    await openStatusTab();
    expect(screen.getByText(t.runtimeStatusUnresolvedShort)).toBeInTheDocument();
  });
});

// C4: the mappings banner passed no `staleErrorLabel`, so a failed RELOAD
// rendered the hard-error text -- which claims no process can be matched and no
// override actions are available. Both clauses are false in that state:
// `mappings` and `specsById` still hold the previous payload, the rows resolve,
// and the overrides work. And `specsSettled` went false with it, so the chip
// disappeared from the rows that ARE genuinely unmatched -- the silent blank
// task 22's N3 removed, reached through the fix for N3.
describe('RuntimeAdminSection failing mappings RELOAD (fix round 1, C4)', () => {
  it('names the stale fact truthfully and keeps the rows, their actions and the chip', async () => {
    const en = messages.en;
    const { fakeApi, stream, rerenderWithLocale } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      statusRows: [
        makeStatus({ spec_id: 'spec_1', state: 'running' }),
        makeStatus({ spec_id: 'spec_orphan', model: 'orphan-model' }),
      ],
      mappingsFailsOnCall: 2,
    });
    stream.setStatus('open');
    await openStatusTab();
    // Resolved and unresolved row side by side, both named.
    expect(await screen.findByText('gw-model')).toBeInTheDocument();
    expect(screen.getByText(t.runtimeStatusUnresolvedShort)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.runtimePinRunning })).toBeInTheDocument();

    // The language switch: `t` is a dep of every loader here, so this re-runs
    // the mappings GET with the component mounted -- and it fails, leaving the
    // previous list in `data`.
    rerenderWithLocale(en);
    await waitFor(() => expect(fakeApi.mappings).toHaveBeenCalledTimes(2));

    // The stale fact, stated as what it is.
    expect(await screen.findByText(en.runtimeMappingsStale)).toBeInTheDocument();
    // NOT the hard-error text, whose two claims are both false here.
    expect(screen.queryByText(en.runtimeMappingsUnavailable)).not.toBeInTheDocument();
    // The row still resolves and still offers its overrides, so a banner
    // claiming otherwise would be the misleading half.
    expect(screen.getByText('gw-model')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: en.runtimePinRunning })).toBeInTheDocument();
    // ...and the genuinely unmatched row keeps its marker rather than going
    // quietly blank.
    expect(screen.getByText(en.runtimeStatusUnresolvedShort)).toBeInTheDocument();
  });
});

// M5: the mapping-delete branch removed `specsById[id]` directly and recorded
// no ticket, so a spec write still in flight for that mapping resurrected the
// deleted mapping's spec. `confirmDelete`'s own comment states this rule for
// the sibling (spec-delete) branch: "a delete is a write to the same cache
// entry, so it takes a ticket too".
//
// The reachable route in: the create form's spec PUT has no watchdog and
// `busy` disables only Submit, so Cancel gets the operator back to a list that
// already holds the new mapping (createMapping resolved first) with NO cache
// entry for it -- which is the mapping-delete branch. Deleting it there, then
// having the PUT land, invents a configured spec for a mapping that is gone.
describe('RuntimeAdminSection mapping delete takes a ticket (fix round 1, M5)', () => {
  it('does not let an in-flight spec write resurrect a deleted mapping', async () => {
    let landSpecPut: (spec: RuntimeSpec) => void = () => {};
    const specPut = new Promise<RuntimeSpec>((resolve) => {
      landSpecPut = resolve;
    });
    const { fakeApi, created, deletedMappingIds } = renderSection({
      mappings: [],
      // A process the agent reports under the spec id the pending PUT will
      // return, so the resurrection is visible where it does harm.
      statusRows: [makeStatus({ spec_id: 'spec_new', model: 'orphan-model' })],
    });

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    // The mapping POST resolves; the spec PUT hangs.
    fakeApi.putRuntimeSpec.mockImplementationOnce(() => specPut);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(created).toHaveLength(1));
    await act(async () => {
      await Promise.resolve();
    });

    // Cancel is not disabled by `busy`, so the operator is back on the list
    // while the PUT is still outstanding -- with the new mapping already in it
    // and no spec cached for it, i.e. the mapping-delete branch.
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));
    fireEvent.click(await screen.findByRole('button', { name: t.mappingDelete }));
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.mappingDelete }),
    );
    await waitFor(() => expect(deletedMappingIds).toEqual(['map_created']));
    // The dialog's exit transition keeps the tab strip aria-hidden until it is
    // unmounted.
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());

    // ...and only now does the spec PUT land.
    await act(async () => {
      landSpecPut(fullSpec({ id: 'spec_new', mapping_id: 'map_created' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    // The cache must stay empty. A resurrected entry gives the status row four
    // override actions that all PUT to a mapping id that no longer exists, on
    // a row `mappingForStatus` can no longer even name.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
    expect(screen.getByText('orphan-model')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimeRestart })).not.toBeInTheDocument();
  });
});

// M6: C7 lifted the restart notices to screen level, and every one of them
// tells the operator to go to the specs tab and clear an override by hand --
// but nothing on the specs tab cleared them (only the three status-tab flows
// did), and the form sub-view early-returns without the banner stack. So the
// operator did exactly what the notice said and landed back on the specs tab
// with that same notice as the first thing they saw.
describe('RuntimeAdminSection a spec save clears the restart notice (fix round 1, M6)', () => {
  it('clears a restart timeout notice when the form save lands no override', async () => {
    vi.useFakeTimers();
    try {
      const { stream } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: fullSpec() },
        statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
      });
      stream.setStatus('open');
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
      await act(async () => {
        await Promise.resolve();
      });
      // The awaited `stopped` never arrives: force_stopped is left in place and
      // the notice says to clear it by hand on the specs tab.
      await act(async () => {
        vi.advanceTimersByTime(RESTART_STOP_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeRestartTimeout)).toBeInTheDocument();

      // Do exactly that: open the spec form (whose admin_state field hydrates
      // from its own GET to the force_stopped the restart stored), clear the
      // override there and save.
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecEditAction }));
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });
      fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecAdminState }));
      fireEvent.click(screen.getByRole('option', { name: t.runtimeClearOverride }));
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
        await Promise.resolve();
      });

      // Back on the specs tab, and the notice must not be the first thing the
      // operator sees after resolving it.
      expect(screen.queryByText(t.runtimeRestartTimeout)).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it('keeps the notice when the save leaves an override in place', async () => {
    vi.useFakeTimers();
    try {
      const { fakeApi, stream } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: fullSpec() },
        statusRows: [makeStatus({ spec_id: 'spec_1', state: 'running' })],
      });
      stream.setStatus('open');
      await act(async () => {
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeLiveStatus }));
      fireEvent.click(screen.getByRole('button', { name: t.runtimeRestart }));
      await act(async () => {
        await Promise.resolve();
      });
      await act(async () => {
        vi.advanceTimersByTime(RESTART_STOP_TIMEOUT_MS + 1000);
        await Promise.resolve();
      });
      expect(screen.getByText(t.runtimeRestartTimeout)).toBeInTheDocument();

      // A save that keeps force_stopped is not the remediation the notice asks
      // for, so the notice is still news. The form hydrates from its own GET,
      // so that is where the override comes from here.
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
      fakeApi.runtimeSpec.mockImplementationOnce(async () =>
        fullSpec({ admin_state: 'force_stopped' }),
      );
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecEditAction }));
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
        await Promise.resolve();
      });

      expect(screen.getByText(t.runtimeRestartTimeout)).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });
});

// M8: the warnings resource was the one left on the two-state shape although
// C1's own title was "every remaining resource". It gates nothing and its
// failure raises a toast that does not auto-dismiss, so this is the mildest
// instance -- but `warningsData ?? []` still makes "this application has no
// advisory warnings" and "we failed to find out" render identically.
describe('RuntimeAdminSection failing warnings GET (fix round 1, M8)', () => {
  it('says the advisory list is unknown rather than rendering it as empty, and recovers', async () => {
    const { fakeApi } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      warnings: ['timeout_ms_below_startup_timeout'],
      warningsFailing: true,
    });

    expect(await screen.findByText(t.runtimeWarningsUnavailable)).toBeInTheDocument();
    // Not the screen-wide read-only treatment: this resource gates nothing.
    expect(
      await screen.findByRole('button', { name: t.runtimeSpecEditAction }),
    ).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.resourceRetry }));
    await waitFor(() => expect(fakeApi.runtimeWarnings).toHaveBeenCalledTimes(2));
    expect(await screen.findByText(t.runtimeTimeoutWarning)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeWarningsUnavailable)).not.toBeInTheDocument();
  });

  it('distinguishes a failed REFRESH from a failed first load', async () => {
    const en = messages.en;
    const { fakeApi, rerenderWithLocale } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
      warnings: ['timeout_ms_below_startup_timeout'],
      warningsFailsOnCall: 2,
    });

    expect(await screen.findByText(t.runtimeTimeoutWarning)).toBeInTheDocument();
    rerenderWithLocale(en);
    await waitFor(() => expect(fakeApi.runtimeWarnings).toHaveBeenCalledTimes(2));

    expect(await screen.findByText(en.runtimeWarningsStale)).toBeInTheDocument();
    expect(screen.queryByText(en.runtimeWarningsUnavailable)).not.toBeInTheDocument();
    // The last known list stays on screen -- that is what `stale-error` means.
    expect(screen.getByText(en.runtimeTimeoutWarning)).toBeInTheDocument();
  });
});

// M9: the re-seed comment claimed the budgets are "never refreshed by a
// background poll, so this can't clobber an in-progress edit". Two triggers
// make that false: `t` is a loader dep, so a language switch re-GETs them with
// the component mounted, and C1 added a Retry button. An unsaved edit snapped
// back to the server's values with no toast and no indication.
describe('RuntimeAdminSection budget draft survives a re-seed (fix round 1, M9)', () => {
  it('keeps an unsaved budget edit across a language switch', async () => {
    const en = messages.en;
    const { fakeApi, putBudgets, rerenderWithLocale } = renderSection({
      gpuBudgets: [
        { vendor: '', index: 0, budget_mb: 40000, expected_uuid: '', expected_name: '' },
      ],
    });

    fireEvent.click(await screen.findByText(t.runtimeLimits));
    const budgetField = await screen.findByLabelText(t.runtimeGpuBudget);
    expect((budgetField as HTMLInputElement).value).toBe('40000');
    fireEvent.change(budgetField, { target: { value: '32000' } });

    rerenderWithLocale(en);
    await waitFor(() => expect(fakeApi.gpuBudgets).toHaveBeenCalledTimes(2));
    // `gpuBudgets` having been CALLED twice only means the re-GET was ISSUED.
    // Its payload -- and the re-seed effect that is what would clobber the
    // draft -- lands microtasks later, so without this flush the assertion
    // below can read the field BEFORE the clobber and pass for the wrong
    // reason. It made this test a 3-in-5 barrier against removing the guard.
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
      await Promise.resolve();
    });

    // The draft is still the operator's, and Save still writes the complete
    // list they can actually see.
    const after = await screen.findByLabelText(en.runtimeGpuBudget);
    expect((after as HTMLInputElement).value).toBe('32000');
    fireEvent.click(screen.getByRole('button', { name: en.save }));
    await waitFor(() => expect(putBudgets).toHaveLength(1));
    expect(putBudgets[0]).toEqual([
      { vendor: '', index: 0, budget_mb: 32000, expected_uuid: '', expected_name: '' },
    ]);
  });

  it('still re-seeds from the authoritative list a successful save feeds back', async () => {
    const { putBudgets } = renderSection({
      gpuBudgets: [
        { vendor: '', index: 0, budget_mb: 40000, expected_uuid: '', expected_name: '' },
      ],
    });

    fireEvent.click(await screen.findByText(t.runtimeLimits));
    const budgetField = await screen.findByLabelText(t.runtimeGpuBudget);
    fireEvent.change(budgetField, { target: { value: '32000' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putBudgets).toHaveLength(1));
    // Saved without a drift snapshot -- the loaded list had none.
    expect(putBudgets[0]).toEqual([
      { vendor: '', index: 0, budget_mb: 32000, expected_uuid: '', expected_name: '' },
    ]);

    // The dirty flag must not survive the save, or the post-save list (which
    // carries the expected_* snapshots the backend takes) would never land.
    // Asserting only the visible budget cannot see that: the draft and the
    // server's answer agree about 32000 and differ ONLY in the expected_*
    // fields, which this form does not render -- so the next Save's BODY is
    // where "we re-seeded" and "we kept the draft" finally part company.
    await waitFor(() =>
      expect((screen.getByLabelText(t.runtimeGpuBudget) as HTMLInputElement).value).toBe('32000'),
    );
    fireEvent.change(screen.getByLabelText(t.runtimeGpuBudget), { target: { value: '16000' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putBudgets).toHaveLength(2));
    expect(putBudgets[1]).toEqual([
      {
        vendor: '',
        index: 0,
        budget_mb: 16000,
        expected_uuid: 'GPU-0-UUID',
        expected_name: 'card-at-0',
      },
    ]);
  });
});

// Task 22b: a row action that performs a strictly LARGER destructive operation
// than the operator asked for.
//
// The row's one Delete means "delete the spec" or "delete the MAPPING", and it
// was decided by `specsById[id]?.configured` -- a cache filled by a sequential
// per-row fan-out that `loadedIdsRef` never retries. So "no entry" was read as
// "no spec" while it still meant "we have not found out": for the length of the
// fan-out on every row, and for the whole mount on a row whose one spec GET
// failed. `confirmDelete` then honoured that reading and called
// `api.deleteMapping`, destroying the model route the operator only meant to
// unconfigure. `disabled: rowBusy` never covered that window, and the
// destructive branch was the DEFAULT when knowledge was missing.
describe('RuntimeAdminSection delete gate (task 22b)', () => {
  /** The row's single Delete, whichever of the two things it currently says. */
  function rowDelete(): HTMLElement {
    return (
      screen.queryByRole('button', { name: t.mappingDelete }) ??
      screen.getByRole('button', { name: t.runtimeSpecDelete })
    );
  }

  /** Drains the two await points a confirmed delete needs to reach its call. */
  async function settleDelete() {
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });
  }

  /**
   * Clicks the row's Delete on a row where it is OFFERED, and confirms it. That
   * second click is the one that reaches an endpoint.
   *
   * The confirmation is required, not merely handled if present. It used to be
   * optional -- `queryByRole('dialog')`, skipped when null -- which made this
   * helper silently do nothing whenever the Delete was still disabled and ate
   * the click (see `waitForEnabledButton`). The test then failed several lines
   * later on `expected [] to deeply equal ['map_1']`, which names neither the
   * swallowed click nor the row that swallowed it. Callers that expect the
   * gate to REFUSE the click use `clickLockedDelete` instead, so nothing here
   * has to guess which of the two it is looking at.
   *
   * `getByRole` and not `findByRole`, deliberately: an enabled click yields its
   * dialog synchronously inside `fireEvent`'s `act()` (measured), so awaiting
   * would only turn an instant, informative error into a 1 s timeout.
   */
  async function clickThroughDelete() {
    fireEvent.click(rowDelete());
    const dialog = screen.getByRole('dialog');
    fireEvent.click(
      within(dialog).queryByRole('button', { name: t.mappingDelete }) ??
        within(dialog).getByRole('button', { name: t.runtimeSpecDelete }),
    );
    await settleDelete();
  }

  /**
   * Clicks the row's Delete on a row where the gate must REFUSE it, and asserts
   * that no confirmation opened -- the observable half of "locked", and what
   * lets `clickThroughDelete` insist on the dialog everywhere else.
   */
  async function clickLockedDelete() {
    fireEvent.click(rowDelete());
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    await settleDelete();
  }

  it('never deletes the mapping while this row’s spec state is unknown', async () => {
    let landLazyGet: (spec: RuntimeSpec) => void = () => {};
    const lazyGet = new Promise<RuntimeSpec>((resolve) => {
      landLazyGet = resolve;
    });
    const { fakeApi, deletedMappingIds, deletedSpecIds } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      // The server HAS a configured spec for this mapping. Nothing on the
      // screen knows that yet, which is the entire point.
      specsByMappingId: { map_1: fullSpec() },
    });
    // Held open BEFORE the fan-out can issue it: `mappings` is `mappingsData ??
    // []`, so the lazy loader's effect finds nothing to load on the first
    // render and only fires once the mappings GET resolves -- which is a
    // microtask, i.e. strictly after this synchronous line.
    fakeApi.runtimeSpec.mockImplementationOnce(() => lazyGet);
    await screen.findByText('gw-model');
    await act(async () => {
      await Promise.resolve();
    });

    const del = rowDelete();
    await clickLockedDelete();

    // THE assertion, and deliberately about the OUTCOME rather than the label:
    // a label that reads wrongly is a nuisance, a model route that no longer
    // exists is data loss. Whatever this control says it does, it must not have
    // deleted the mapping.
    expect(fakeApi.deleteMapping).not.toHaveBeenCalled();
    expect(deletedMappingIds).toEqual([]);
    // Nor may it have quietly done the other one instead.
    expect(fakeApi.deleteRuntimeSpec).not.toHaveBeenCalled();
    expect(deletedSpecIds).toEqual([]);
    expect(screen.getByText('gw-model')).toBeInTheDocument();

    // How that is achieved: the action is still offered, but locked -- and it
    // says why, because a greyed-out control with no account of itself is its
    // own defect (RowAction.title, forwarded on the inline path).
    expect(del).toHaveAttribute('aria-disabled', 'true');
    fireEvent.mouseOver(del);
    expect(await screen.findByRole('tooltip')).toHaveTextContent(t.runtimeSpecDeleteStateLoading);

    // And it resolves itself the moment the read answers.
    await act(async () => {
      landLazyGet(fullSpec());
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(await screen.findByRole('button', { name: t.runtimeSpecDelete })).toBeEnabled();
  });

  it('offers the spec delete on that same row once the read answers', async () => {
    const { fakeApi, deletedSpecIds, deletedMappingIds } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
    });
    await screen.findByText('gw-model');
    await act(async () => {
      await Promise.resolve();
    });

    // Settled and configured: the smaller operation, offered and working.
    //
    // The single flush above is not what settles this row -- awaiting the
    // ENABLED control is (see `waitForEnabledButton`). Measured without it,
    // 5/5 runs failed here on `Received element is not enabled: <button
    // aria-label="Spezifikation löschen" disabled="">` at slowness step 5.
    // Waiting first also moves the mapping-delete check into the settled
    // state, where it is the assertion that matters: before the read lands the
    // label is `t.runtimeSpecDelete` whatever the row turns out to be, so an
    // absent `t.mappingDelete` there says nothing at all.
    await waitForEnabledButton(t.runtimeSpecDelete);
    expect(screen.queryByRole('button', { name: t.mappingDelete })).not.toBeInTheDocument();
    await clickThroughDelete();
    expect(deletedSpecIds).toEqual(['map_1']);
    expect(fakeApi.deleteMapping).not.toHaveBeenCalled();
    expect(deletedMappingIds).toEqual([]);
  });

  // M5, first half: "no cache entry" legitimately means "no spec" for a mapping
  // created through the form whose spec PUT then failed -- `submitCreate` seeds
  // `loadedIdsRef` AND `specLoadSettled` for it, so the state is known, and the
  // partial failure is precisely the case where the operator wants the mapping
  // gone again. The gate must not take that away.
  it('keeps the mapping delete on a created mapping whose spec PUT failed', async () => {
    const { fakeApi, created, deletedMappingIds, deletedSpecIds } = renderSection({
      mappings: [],
    });

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    // The mapping POST succeeds, the spec PUT does not: a partial failure, so
    // there is genuinely no spec and nothing in the cache to say so.
    fakeApi.putRuntimeSpec.mockImplementationOnce(() => Promise.reject(new Error('spec failed')));
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(created).toHaveLength(1));
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });
    // The refused create stays open as the new mapping's Edit; leaving it
    // brings the list back.
    fireEvent.click(await screen.findByRole('button', { name: t.cancel }));

    const del = await screen.findByRole('button', { name: t.mappingDelete });
    expect(del).toBeEnabled();
    await clickThroughDelete();
    expect(deletedMappingIds).toEqual(['map_created']);
    expect(fakeApi.deleteRuntimeSpec).not.toHaveBeenCalled();
    expect(deletedSpecIds).toEqual([]);
  });

  // M5, second half: a spec that was just DELETED. `commitSpecCache` writes an
  // `emptySpec` for it, so the entry exists and says "not configured" -- the
  // one case where the cache answers the question negatively by itself. The
  // next Delete on that row is the mapping delete, and must still work.
  it('keeps the mapping delete on a row whose spec was just deleted', async () => {
    const { fakeApi, deletedSpecIds, deletedMappingIds } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
    });
    await screen.findByText('gw-model');
    await act(async () => {
      await Promise.resolve();
    });

    // Same gate as the test above, and the reason `clickThroughDelete` now
    // insists on its dialog: without the wait, 5/5 runs at slowness step 5 hit
    // the disabled Delete, the click was eaten, the old helper skipped the
    // confirmation it could not find, and the test failed two lines down on
    // `expected [] to deeply equal ['map_1']`.
    await waitForEnabledButton(t.runtimeSpecDelete);
    await clickThroughDelete();
    expect(deletedSpecIds).toEqual(['map_1']);
    // The dialog's exit transition keeps the rest of the screen aria-hidden
    // until it is unmounted.
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());

    const del = await screen.findByRole('button', { name: t.mappingDelete });
    expect(del).toBeEnabled();
    await clickThroughDelete();
    expect(deletedMappingIds).toEqual(['map_1']);
    expect(fakeApi.deleteRuntimeSpec).toHaveBeenCalledTimes(1);
  });

  // The permanent case, and the reason the gate cannot key on `specLoadSettled`
  // alone: the loader's `finally` records a FAILED GET as settled too (it has
  // to -- `specsSettled` gates the `Unmatched` marker and must not wedge). A
  // rejected GET answers nothing, so it must not license the mapping delete
  // either -- and since `loadedIdsRef` never retries, it would license it for
  // the rest of the mount. Edit is the retry: it is non-destructive, left
  // ungated on purpose, and does its own GET.
  it('locks the delete on a row whose spec read FAILED, and Edit re-answers it', async () => {
    const { fakeApi, deletedMappingIds, deletedSpecIds } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: unconfiguredSpec('map_1') },
    });
    fakeApi.runtimeSpec.mockImplementationOnce(() => Promise.reject(new Error('spec GET failed')));
    await screen.findByText('gw-model');
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });

    const del = rowDelete();
    await clickLockedDelete();
    expect(fakeApi.deleteMapping).not.toHaveBeenCalled();
    expect(deletedMappingIds).toEqual([]);
    expect(deletedSpecIds).toEqual([]);
    expect(del).toHaveAttribute('aria-disabled', 'true');
    // A different sentence from the still-loading one: this state does not
    // resolve itself, so the tooltip names the way out instead of asking for
    // patience.
    fireEvent.mouseOver(del);
    expect(await screen.findByRole('tooltip')).toHaveTextContent(t.runtimeSpecDeleteStateUnknown);

    // Take that way out. The Edit GET answers the question, so the control is
    // no longer dead for the rest of the mount.
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecEditAction }));
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });
    fireEvent.click(await screen.findByRole('button', { name: t.cancel }));

    const retried = await screen.findByRole('button', { name: t.mappingDelete });
    expect(retried).toBeEnabled();
    await clickThroughDelete();
    expect(deletedMappingIds).toEqual(['map_1']);
  });
});

// Sonar typescript:S6479 (task 24e §4.2): both editable row lists were keyed by
// their ARRAY INDEX while supporting mid-list removal (`rows.filter((_, i) => i
// !== idx)`). An index is not an identity there: deleting row n shifts every
// later row down, so React reconciles row n+1's data onto row n's element and
// DESTROYS the last element instead of the deleted one. Everything the DOM node
// owns rather than the props -- focus, caret, selection -- therefore lands on
// the wrong row, or nowhere, exactly when the operator is mid-edit.
//
// Both tests below assert the surviving rows' VALUES (which a controlled input
// renders correctly either way) AND the node identity (which is what the index
// key actually broke): the node the operator was typing into must still be in
// the document, still hold its own row, and still have focus.
describe('RuntimeAdminSection row identity across a mid-list delete (Sonar S6479)', () => {
  it('keeps every surviving GPU row on its own values and its own DOM node', async () => {
    renderSection();

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    for (let i = 0; i < 3; i += 1) {
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
    }
    // addGpuRow proposes indices 0/1/2; give each row a distinct VRAM so a
    // misbinding is visible in the values and not just in the row count.
    ['1000', '2000', '3000'].forEach((mb, i) => {
      fireEvent.change(
        screen.getByLabelText(t.runtimeSpecVram, { selector: `#runtime-spec-gpu-vram-${i}` }),
        { target: { value: mb } },
      );
    });

    // The operator is editing the LAST row when they remove the middle one.
    const editing = screen.getByLabelText(t.runtimeSpecVram, {
      selector: '#runtime-spec-gpu-vram-2',
    }) as HTMLInputElement;
    editing.focus();
    expect(document.activeElement).toBe(editing);

    fireEvent.click(screen.getAllByRole('button', { name: t.runtimeSpecGpuRemove })[1]);

    expect(
      (screen.getAllByLabelText(t.runtimeSpecGpuIndex) as HTMLInputElement[]).map((el) => el.value),
    ).toEqual(['0', '2']);
    expect(
      (screen.getAllByLabelText(t.runtimeSpecVram) as HTMLInputElement[]).map((el) => el.value),
    ).toEqual(['1000', '3000']);
    // The node the operator was in survived the delete, still carries its own
    // row, and kept the caret. With an index key React removes THIS node and
    // rebinds row 2's values onto row 1's node instead.
    expect(editing.isConnected).toBe(true);
    expect(editing.value).toBe('3000');
    expect(document.activeElement).toBe(editing);
  });

  it('keeps every surviving GPU-budget row on its own values and its own DOM node', async () => {
    renderSection({
      gpuBudgets: [
        { vendor: '', index: 0, budget_mb: 10000, expected_uuid: '', expected_name: '' },
        { vendor: '', index: 1, budget_mb: 20000, expected_uuid: '', expected_name: '' },
        { vendor: '', index: 2, budget_mb: 30000, expected_uuid: '', expected_name: '' },
      ],
    });

    fireEvent.click(await screen.findByText(t.runtimeLimits));
    const editing = (await screen.findByLabelText(t.runtimeGpuBudget, {
      selector: '#runtime-budget-mb-2',
    })) as HTMLInputElement;
    editing.focus();
    expect(document.activeElement).toBe(editing);

    fireEvent.click(screen.getAllByRole('button', { name: t.runtimeSpecGpuRemove })[1]);

    expect(
      (screen.getAllByLabelText(t.runtimeSpecGpuIndex) as HTMLInputElement[]).map((el) => el.value),
    ).toEqual(['0', '2']);
    expect(
      (screen.getAllByLabelText(t.runtimeGpuBudget) as HTMLInputElement[]).map((el) => el.value),
    ).toEqual(['10000', '30000']);
    expect(editing.isConnected).toBe(true);
    expect(editing.value).toBe('30000');
    expect(document.activeElement).toBe(editing);
  });
});

// The spec form's GPU rows: pick a reported card by name, get its index.
//
// The case this is designed around is 4x or 8x of the SAME card, which is the
// normal AI-server build rather than an edge case -- a picker labelled by name
// alone would read as eight copies of one string and be useless exactly where
// it is most needed.
describe('RuntimeAdminSection spec GPU picker', () => {
  // Eight identical cards, distinguishable only by index, PCI bus id and UUID
  // -- i.e. the real thing.
  function eightIdenticalCards(): HardwareGPU[] {
    return Array.from({ length: 8 }, (_, i) => ({
      index: i,
      name: 'NVIDIA GeForce RTX 4090',
      uuid: `GPU-${String(i).repeat(8)}-dead-beef`,
      // Real bus ids are hex and non-contiguous, e.g. 0x21, 0x25, 0x29 ...
      pci_bus_id: `00000000:${(0x21 + i * 4).toString(16).padStart(2, '0')}:00.0`,
      memory_total_bytes: 24 * 1024 * 1024 * 1024,
    }));
  }

  async function openSpecFormWithOneGpuRow() {
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecGpuAdd }));
  }

  it('selects a card by name and writes its index into the GPU index field', async () => {
    renderSection({
      hardware: makeHardware([
        { index: 0, name: 'RTX 4090', uuid: 'GPU-aaa', memory_total_bytes: 0 },
        { index: 3, name: 'RTX A6000', uuid: 'GPU-bbb', memory_total_bytes: 0 },
      ]),
    });
    await openSpecFormWithOneGpuRow();

    const indexField = (await screen.findByLabelText(t.runtimeSpecGpuIndex)) as HTMLInputElement;
    expect(indexField.value).toBe('0');

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecGpuPick }));
    fireEvent.click(await screen.findByRole('option', { name: /RTX A6000/ }));

    expect(indexField.value).toBe('3');
  });

  it('makes eight identically named cards individually distinguishable and picks the right one', async () => {
    renderSection({ hardware: makeHardware(eightIdenticalCards()) });
    await openSpecFormWithOneGpuRow();

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecGpuPick }));
    const options = await screen.findAllByRole('option');
    // 8 cards + the placeholder.
    expect(options).toHaveLength(9);

    // THE REQUIREMENT: no two options read the same. A list of eight identical
    // strings fails an operator even though the values behind it differ.
    const labels = options.map((o) => o.textContent ?? '');
    expect(new Set(labels).size).toBe(labels.length);

    // And each one still carries what a human recognises the card by, plus the
    // handle that maps to a physical slot.
    expect(labels).toContain('GPU 5 · NVIDIA GeForce RTX 4090 · 00000000:35:00.0');

    fireEvent.click(screen.getByRole('option', { name: /00000000:35:00\.0/ }));
    expect((screen.getByLabelText(t.runtimeSpecGpuIndex) as HTMLInputElement).value).toBe('5');
  });

  it('falls back to a shortened UUID when the agent reports no PCI bus id', async () => {
    renderSection({
      hardware: makeHardware([
        {
          index: 0,
          name: 'RTX 4090',
          uuid: 'GPU-a1b2c3d4-5e6f-7788-99aa-bbccddeeff00',
          memory_total_bytes: 0,
        },
        {
          index: 1,
          name: 'RTX 4090',
          uuid: 'GPU-99887766-5e6f-7788-99aa-bbccddeeff00',
          memory_total_bytes: 0,
        },
      ]),
    });
    await openSpecFormWithOneGpuRow();

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecGpuPick }));
    const labels = (await screen.findAllByRole('option')).map((o) => o.textContent ?? '');
    expect(labels).toContain('GPU 0 · RTX 4090 · a1b2c3d4…');
    expect(labels).toContain('GPU 1 · RTX 4090 · 99887766…');
  });

  it('still labels every option distinctly when a host reports neither bus id nor UUID (AMD/Apple)', async () => {
    renderSection({
      hardware: makeHardware([
        { index: 0, name: 'Radeon Pro W7900', memory_total_bytes: 0 },
        { index: 1, name: 'Radeon Pro W7900', memory_total_bytes: 0 },
      ]),
    });
    await openSpecFormWithOneGpuRow();

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecGpuPick }));
    const labels = (await screen.findAllByRole('option')).map((o) => o.textContent ?? '');
    expect(labels).toContain('GPU 0 · Radeon Pro W7900');
    expect(labels).toContain('GPU 1 · Radeon Pro W7900');
  });

  // A machine that has never reported, or a CPU-only host: no picker at all
  // (an empty dropdown reads as broken), a sentence saying why, and the index
  // field still fully usable -- this branch has twice shipped a control that
  // failed closed when a resource had not resolved.
  it('omits the picker and explains itself when the server has reported no GPUs, while manual entry still works', async () => {
    const { putSpecs, created } = renderSection(); // default hardware: { available: false }
    await openSpecFormWithOneGpuRow();

    expect(await screen.findByText(t.runtimeSpecGpuNoTelemetry)).toBeInTheDocument();
    expect(screen.queryByRole('combobox', { name: t.runtimeSpecGpuPick })).not.toBeInTheDocument();

    const indexField = screen.getByLabelText(t.runtimeSpecGpuIndex);
    expect(indexField).not.toBeDisabled();
    fireEvent.change(indexField, { target: { value: '2' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecVram), { target: { value: '18000' } });

    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(created).toHaveLength(1));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.gpus).toEqual([
      { vendor: '', index: 2, vram_estimate_mb: 18000, vram_measured_mb: 0 },
    ]);
  });

  // duplicateGpuIndex refuses a collision at submit and the backend refuses it
  // again, so offering an index only to fail validation afterwards is a worse
  // experience than not offering it.
  it("does not offer an index a sibling row already uses, but keeps offering the row's own", async () => {
    renderSection({
      hardware: makeHardware([
        { index: 0, name: 'Card A', memory_total_bytes: 0 },
        { index: 1, name: 'Card B', memory_total_bytes: 0 },
        { index: 2, name: 'Card C', memory_total_bytes: 0 },
      ]),
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    const addGpu = await screen.findByRole('button', { name: t.runtimeSpecGpuAdd });
    fireEvent.click(addGpu); // row 0 -> index 0
    fireEvent.click(addGpu); // row 1 -> index 1

    const pickers = screen.getAllByRole('combobox', { name: t.runtimeSpecGpuPick });
    expect(pickers).toHaveLength(2);

    fireEvent.mouseDown(pickers[0]);
    const labels = (await screen.findAllByRole('option')).map((o) => o.textContent ?? '');
    expect(labels).toContain('GPU 0 · Card A'); // its own -- still shown, or the select reads as unset
    expect(labels).toContain('GPU 2 · Card C');
    expect(labels.some((l) => l.includes('Card B'))).toBe(false); // held by row 1
  });

  // Telemetry can be behind reality. A hand-typed index for a card the server
  // has not reported must not make the picker claim something else is selected.
  it('leaves the picker on its placeholder for a hand-typed index telemetry does not know', async () => {
    renderSection({
      hardware: makeHardware([{ index: 0, name: 'Card A', memory_total_bytes: 0 }]),
    });
    await openSpecFormWithOneGpuRow();

    fireEvent.change(screen.getByLabelText(t.runtimeSpecGpuIndex), { target: { value: '7' } });

    expect((screen.getByLabelText(t.runtimeSpecGpuIndex) as HTMLInputElement).value).toBe('7');
    expect(screen.getByRole('combobox', { name: t.runtimeSpecGpuPick }).textContent).toBe(
      t.runtimeSpecGpuPickPlaceholder,
    );
  });
});

// ---------------------------------------------------------------------------
// set_visible_devices: the checkbox that turns the GPU rows from a declaration
// into an enforcement.
// ---------------------------------------------------------------------------

describe('RuntimeAdminSection set_visible_devices', () => {
  // Fills the create form's mandatory fields and turns the checkbox on.
  // Returns nothing: every assertion below is about what the form did with it.
  async function openCreateWithVisibleDevices() {
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByLabelText(t.runtimeSpecSetVisibleDevices));
  }

  it('sends the flag with the GPU rows it applies to', async () => {
    const { putSpecs } = renderSection();
    await openCreateWithVisibleDevices();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
    fireEvent.change(screen.getByLabelText(t.runtimeSpecGpuIndex), { target: { value: '3' } });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.set_visible_devices).toBe(true);
    expect(putSpecs[0].body.gpus).toEqual([
      { vendor: '', index: 3, vram_estimate_mb: 0, vram_measured_mb: 0 },
    ]);
  });

  // Trap 2 lives here and nowhere else: nothing can ENFORCE that an argument
  // naming a device number is written in the child's numbering, because the
  // agent cannot parse an arbitrary model server's argv. Saying it at the
  // checkbox is the whole of the mitigation, so its absence is a regression.
  it('states the child-side renumbering where the option is turned on', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    const hint = await screen.findByText(t.runtimeSpecSetVisibleDevicesHint);
    expect(hint).toBeInTheDocument();
    // Not merely present -- it has to actually carry the consequence.
    expect(t.runtimeSpecSetVisibleDevicesHint).toMatch(/0/);
    expect(t.runtimeSpecSetVisibleDevicesHint).toContain('--main-gpu');
  });

  // Trap 1: an EMPTY visibility value does not mean "no restriction", it means
  // nothing is visible. Caught before the round trip, like the reserved-env-key
  // and duplicate-GPU-index checks.
  it('refuses the option with no GPU rows before ever calling the API', async () => {
    const { created, putSpecs } = renderSection();
    await openCreateWithVisibleDevices();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    expect(await screen.findByText(t.errorRuntimeSpecVisibleDevicesNoGpus)).toBeInTheDocument();
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  // Trap 3, in every spelling and for all three owned variables. HIP is in the
  // list although the agent never sets it: it selects from what ROCR already
  // left visible, so a hand-set HIP list on top of agent-managed ROCR
  // filtering leaves the child with no usable device.
  it.each([
    'CUDA_VISIBLE_DEVICES',
    'cuda_visible_devices',
    'ROCR_VISIBLE_DEVICES',
    'Hip_Visible_Devices',
    // #434: the Vulkan list the agent sets for a Vulkan spec.
    'GGML_VK_VISIBLE_DEVICES',
    'ggml_vk_visible_devices',
  ])('refuses the option alongside a hand-set %s', async (key) => {
    const { created, putSpecs } = renderSection();
    await openCreateWithVisibleDevices();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
    fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
      target: { value: `${key}=0,1` },
    });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    expect(
      await screen.findByText(new RegExp(t.errorRuntimeSpecVisibleDevicesConflict.slice(0, 24))),
    ).toBeInTheDocument();
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  // The same variable is fine when the option is OFF: the refusal is about two
  // sources for one value, never about the variable itself. An operator who
  // wants to pin devices by hand still can.
  it('accepts a hand-set visibility variable when the option is off', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
      target: { value: 'CUDA_VISIBLE_DEVICES=0,1' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.set_visible_devices).toBe(false);
    expect(putSpecs[0].body.env).toEqual({ CUDA_VISIBLE_DEVICES: '0,1' });
  });

  // ONEAPI_DEVICE_SELECTOR is deliberately NOT owned: composing it with the
  // option is the documented escape hatch for a runtime the agent has no
  // vendor mapping for, so refusing it would break the very thing
  // ${HOST_GPU_IDS} exists for.
  it('lets ONEAPI_DEVICE_SELECTOR compose with the option', async () => {
    const { putSpecs } = renderSection();
    await openCreateWithVisibleDevices();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
    fireEvent.change(screen.getByLabelText(t.runtimeSpecEnv), {
      target: { value: 'ONEAPI_DEVICE_SELECTOR=level_zero:${HOST_GPU_IDS}' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.set_visible_devices).toBe(true);
    expect(putSpecs[0].body.env).toEqual({
      ONEAPI_DEVICE_SELECTOR: 'level_zero:${HOST_GPU_IDS}',
    });
  });

  // Hydration: the edit form must show the STORED value, or a save would
  // silently turn the option off on a spec that had it on.
  it('hydrates the checkbox from the stored spec', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: fullSpec() },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });
    const checkbox = screen.getByLabelText(t.runtimeSpecSetVisibleDevices) as HTMLInputElement;
    expect(checkbox.checked).toBe(true);
  });
});

describe('RuntimeAdminSection visibility mode', () => {
  it('shows the mode select only when set_visible_devices is on and round-trips args', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          id: 'spec_1',
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          set_visible_devices: true,
          visible_devices_mode: 'env',
          args: ['--device', '${CUDA_DEVICES}'],
          gpus: [{ vendor: '', index: 0, vram_estimate_mb: 1000, vram_measured_mb: 0 }],
        }),
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    // Control is present because the checkbox is on, and shows the stored 'env'.
    const combo = screen.getByRole('combobox', { name: t.runtimeSpecVisibleDevicesMode });
    expect(combo).toHaveTextContent(t.runtimeSpecVisibleDevicesModeEnv);
    // Switch to args (MUI Select idiom).
    fireEvent.mouseDown(combo);
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecVisibleDevicesModeArgs }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.visible_devices_mode).toBe('args');
  });

  function argsModeSpec(args: string[], content: string) {
    return makeSpec({
      configured: true,
      id: 'spec_1',
      mapping_id: 'map_1',
      binary: '/opt/strata/strata.cmd',
      set_visible_devices: true,
      visible_devices_mode: 'args',
      args,
      config_files: [{ name: 'strata.json', content }],
      gpus: [{ vendor: '', index: 0, vram_estimate_mb: 1000, vram_measured_mb: 0 }],
    });
  }

  it('accepts args mode with the card list only in a config file', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: argsModeSpec(['serve'], '{"gpu": "${HOST_GPU_IDS_MAIN_LAST}"}'),
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.visible_devices_mode).toBe('args');
  });

  it('accepts args mode with ${HOST_GPU_IDS} in args', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: argsModeSpec(['--gpus', '${HOST_GPU_IDS}'], '{}') },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
  });

  it('refuses args mode with only a single-device token before calling the API', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: argsModeSpec(['--device', '${CUDA_FIRST_DEVICE}'], '{"gpu": "0,1"}'),
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(
      await screen.findByText(t.errorRuntimeSpecVisibleDevicesArgsNoPlaceholder),
    ).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });

  it('hides the mode select when set_visible_devices is off', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          id: 'spec_1',
          mapping_id: 'map_1',
          set_visible_devices: false,
        }),
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    expect(
      screen.queryByRole('combobox', { name: t.runtimeSpecVisibleDevicesMode }),
    ).not.toBeInTheDocument();
  });
});

/**
 * The model-mapping tab: the SAME table and the SAME edit mask an ordinary
 * application gets (`MappingSection`), minus the actions that would mint or
 * destroy rows the launch specs depend on -- and with the ownership boundary
 * enforced in the one direction the spec form does not enforce it.
 */
describe('RuntimeAdminSection model-mapping tab', () => {
  it('places the model-mapping tab to the LEFT of the runtime specs', async () => {
    renderSection({ mappings: [makeMapping({ id: 'map_1' })] });
    await screen.findByText('gw-model');
    // STRUCTURAL: pins the tab's existence AND its position, which is what was
    // asked for ("links vom RUNTIME-SPEZIFIKATIONEN").
    expect(screen.getAllByRole('tab').map((el) => el.textContent)).toEqual([
      t.runtimeMappingTab,
      t.runtimeSpecs,
      t.runtimeCoresidency,
      t.rpcTab,
      t.binariesTab,
      t.runtimeLimits,
      t.runtimeLiveStatus,
    ]);
  });

  it('shares its saved column layout with the ordinary mapping table (one storageKey)', async () => {
    // The user-facing requirement is "dieselbe config": a column hidden on the
    // ordinary mapping screen is hidden here too. ListTable persists that under
    // `table.<storageKey>.hidden`, mirrored to localStorage at `op.pref.` + key.
    // Seeding the ORDINARY table's key and seeing this tab honour it proves the
    // two share one key -- and fails against a build where this tab kept its own
    // (`op.runtimeMappings`), because the seed would not reach it.
    window.localStorage.setItem('op.pref.table.op.mappings.hidden', JSON.stringify(['app']));
    try {
      renderSection({ mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-model' })] });
      await screen.findByText('gw-model');
      fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
      // The gateway column stays; the app-model-name column is hidden by the
      // seed that belongs to the OTHER table.
      expect(screen.getByRole('columnheader', { name: t.mappingGatewayName })).toBeInTheDocument();
      expect(screen.queryByRole('columnheader', { name: t.mappingAppName })).toBeNull();
    } finally {
      window.localStorage.removeItem('op.pref.table.op.mappings.hidden');
    }
  });

  it("labels the two tabs' status columns with two different words", async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: makeSpec({ configured: true, mapping_id: 'map_1' }) },
    });
    await screen.findByText('gw-model');

    // The specs tab is open on mount. Its status column means the PROCESS's
    // running/stopped/unknown, so it must NOT be the bare `Status` the tab one
    // to the left uses for the MAPPING's active/disabled -- two adjacent tabs
    // must not label two different facts with one word. Both directions are
    // asserted on purpose: only the negative fails if the column is relabelled
    // back to `tableStatus`, and only the positive fails if it drifts to some
    // third string.
    expect(
      await screen.findByRole('columnheader', { name: t.runtimeLiveStatus }),
    ).toBeInTheDocument();
    expect(screen.queryByRole('columnheader', { name: t.tableStatus })).toBeNull();

    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    expect(await screen.findByRole('columnheader', { name: t.tableStatus })).toBeInTheDocument();
    expect(screen.queryByRole('columnheader', { name: t.runtimeLiveStatus })).toBeNull();
  });

  it('shows the mapping table without the actions that would break a launch spec', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-model' })],
      specsByMappingId: { map_1: makeSpec({ configured: true, mapping_id: 'map_1' }) },
    });
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));

    // The mapping table's own columns, and NOT the specs table's.
    expect(await screen.findByRole('columnheader', { name: t.mappingAppName })).toBeInTheDocument();
    expect(screen.getByText(t.statusActive)).toBeInTheDocument();
    expect(screen.queryByRole('columnheader', { name: t.runtimeSpecBinary })).toBeNull();

    // BEHAVIOURAL: edit, the status toggle AND the per-row benchmark are offered...
    expect(screen.getByRole('button', { name: t.mappingEdit })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.tokenActionDisable })).toBeInTheDocument();
    // "Benchmark bleibt": it comes back as a row action because, unlike
    // create/sync/delete, it neither creates nor destroys a row -- it only
    // MEASURES one -- so the argument that dropped those never reached it.
    expect(screen.getByRole('button', { name: t.runBenchmark })).toBeInTheDocument();
    // ...and nothing that creates or destroys a row. Delete is what the
    // operator asked to drop; create/sync are the same argument (a mapping
    // created here would have no spec, a sync disables every mapping whose app
    // model name the agent does not list).
    expect(screen.queryByRole('button', { name: t.mappingDelete })).toBeNull();
    expect(screen.queryByRole('button', { name: t.mappingCreate })).toBeNull();
    expect(screen.queryByRole('button', { name: t.syncModels })).toBeNull();
    expect(screen.getByText(t.runtimeMappingCreateHint)).toBeInTheDocument();
  });

  it('drills into the benchmark sub-view from a row, under ONE breadcrumb bar', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-model' })],
    });
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));

    // The row action opens the CONSOLIDATED benchmark area (BenchmarkSection),
    // pre-scoped to this mapping. Its panel heading carries the server name.
    fireEvent.click(await screen.findByRole('button', { name: t.runBenchmark }));
    expect(
      await screen.findByRole('heading', { name: `${t.benchmarkArea} — ${server.name}` }),
    ).toBeInTheDocument();

    // THE hazard this sub-view exists to avoid: BenchmarkSection must NOT carry
    // its own breadcrumb wrapper on top of the one RuntimeAdminSection already
    // renders. Exactly one <nav> trail, extending the section's own.
    expect(screen.getAllByRole('navigation', { name: t.breadcrumb })).toHaveLength(1);

    // The trail's clickable ancestor returns to the tabbed view, on the tab we
    // came from -- proving it is the section's trail, not a second bar.
    fireEvent.click(screen.getByRole('button', { name: application.endpoint }));
    expect(await screen.findByRole('button', { name: t.mappingEdit })).toBeInTheDocument();
  });

  // The server's first application is not necessarily this one. The row
  // action names the mapping's own application, so the benchmark sub-view
  // reads the mapping's images-only marker from this application's mappings.
  it("scopes the benchmark sub-view to the mapping's own application, not the server's first", async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-model', images_only: true })],
      serverApplications: [
        { ...application, id: 'app_0', type: 'vllm', endpoint: 'https://s0.example.test:8000' },
        application,
      ],
    });
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    fireEvent.click(await screen.findByRole('button', { name: t.runBenchmark }));

    const start = await screen.findByRole('button', { name: t.benchmarkStart });
    await waitFor(() => expect(start).toBeDisabled());
    expect(start).toHaveAccessibleDescription(t.benchmarkImagesOnlyHint);
  });

  it('edits the two fields the mapping owns and never sends the one the spec owns', async () => {
    const { updatedMappings } = renderSection({
      mappings: [
        makeMapping({ id: 'map_1', gateway_model_name: 'gw-model', app_model_name: 'app-old' }),
      ],
    });
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    fireEvent.click(await screen.findByRole('button', { name: t.mappingEdit }));
    await screen.findByLabelText(t.mappingGatewayName);

    // STRUCTURAL: the ownership boundary, read off the DOM attribute rather
    // than by typing -- jsdom accepts fireEvent.change on a readOnly input.
    expect(document.querySelector('#mapping-app-name')).toHaveAttribute('readonly');
    expect(document.querySelector('#mapping-gateway-name')).not.toHaveAttribute('readonly');
    expect(screen.getByText(t.mappingAppNameReadOnly)).toBeInTheDocument();

    fireEvent.change(screen.getByLabelText(t.mappingGatewayName), {
      target: { value: 'gw-renamed' },
    });
    // A non-native MUI Select: open it, then click the option. `fireEvent.change`
    // has no value setter to drive here.
    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.tableStatus }));
    fireEvent.click(await screen.findByRole('option', { name: t.statusDisabled }));
    fireEvent.click(screen.getByRole('button', { name: t.mappingSave }));

    await waitFor(() => expect(updatedMappings).toHaveLength(1));
    // BEHAVIOURAL: the PATCH is pointer-gated per field, so an ABSENT key
    // carries no value for that field -- which is what makes the two screens
    // non-overlapping WRITERS. This pins the BODY, and nothing more: the
    // backend re-writes the whole row it loaded, so two PATCHes in flight at
    // once still lose an update no matter which keys each one names
    // (11-risks-and-technical-debt.md §11.1). Do not read a green here as
    // "the race is closed".
    expect(updatedMappings[0].body.gateway_model_name).toBe('gw-renamed');
    expect(updatedMappings[0].body.status).toBe('disabled');
    expect(updatedMappings[0].body).not.toHaveProperty('app_model_name');
  });

  it("shows the reasoning field by the launch spec's effective type", async () => {
    // A llama_cpp spec carries levels: the field shows.
    renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-model' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, binary: 'llama-server', effective_type: 'llama_cpp' }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    fireEvent.click(await screen.findByRole('button', { name: t.mappingEdit }));
    await screen.findByLabelText(t.mappingGatewayName);
    expect(screen.getByRole('combobox', { name: t.mappingReasoning })).toBeInTheDocument();
    cleanup();

    // Without a spec there is no covered kind (the backend reads custom).
    renderSection({ mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-model' })] });
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    fireEvent.click(await screen.findByRole('button', { name: t.mappingEdit }));
    await screen.findByLabelText(t.mappingGatewayName);
    expect(screen.queryByRole('combobox', { name: t.mappingReasoning })).toBeNull();
  });

  it("runs the shared mask's context probe on this tab and fills the field", async () => {
    const probeMappingContext = vi.fn(async () => ({
      running: true,
      server_id: 'srv_1',
      scope: 'context-probe',
      total: 1,
      done: 0,
    })) as unknown as PortalApi['probeMappingContext'];
    const benchmarkStatus = vi.fn(async () => ({
      running: false,
      server_id: 'srv_1',
      scope: 'context-probe',
      total: 1,
      done: 1,
      results: [
        {
          mapping_id: 'map_1',
          gateway_model_name: 'gw-model',
          gen_tokens_per_second: 0,
          prompt_tokens_per_second: 0,
          load_time_ms: 0,
          context_size: 8192,
        },
      ],
    })) as unknown as PortalApi['benchmarkStatus'];

    const { updatedMappings } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      // An application path set through the API, which the gateway's probe
      // uses ahead of the one it derives.
      application: { ...application, context_probe_path: '/props' },
      probeMappingContext,
      benchmarkStatus,
    });
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    fireEvent.click(await screen.findByRole('button', { name: t.mappingEdit }));

    // "Der selbe Edit" includes the probe, and the probe is the one part of the
    // shared mask with an async loop -- which is why `pollIntervalMs` is
    // forwarded to `MappingForm` from here as well as from `MappingSection`.
    // Without that forward this test cannot exist: the poll falls back to the
    // shared helper's ~2 s cadence and the assertion below times out.
    const probeBtn = await screen.findByRole('button', { name: t.mappingProbeContext });
    await waitFor(() => expect(probeBtn).toBeEnabled());
    fireEvent.click(probeBtn);

    await waitFor(() => expect(probeMappingContext).toHaveBeenCalledWith('map_1'));
    await waitFor(() =>
      expect((screen.getByLabelText(t.mappingContextSize) as HTMLInputElement).value).toBe('8192'),
    );
    // Fill only -- the operator still saves. Identical to the ordinary screen.
    expect(updatedMappings).toHaveLength(0);
  });

  // The application form clears all three probe fields for server_agent, so
  // this is the application every portal-created agent carries. The gateway
  // derives its context probe, and the button does not wait for a path.
  it('offers the context probe for an application without a context_probe_path', async () => {
    const benchmarkStatus = vi.fn(async () => ({
      running: false,
      server_id: 'srv_1',
      scope: 'context-probe',
      total: 1,
      done: 1,
      results: [
        {
          mapping_id: 'map_1',
          gateway_model_name: 'gw-model',
          gen_tokens_per_second: 0,
          prompt_tokens_per_second: 0,
          load_time_ms: 0,
          context_size: 32768,
        },
      ],
    })) as unknown as PortalApi['benchmarkStatus'];

    const { fakeApi } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      application: {
        ...application,
        loaded_models_path: '',
        loaded_models_format: '',
        context_probe_path: '',
      },
      benchmarkStatus,
    });
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    fireEvent.click(await screen.findByRole('button', { name: t.mappingEdit }));

    const probeBtn = await screen.findByRole('button', { name: t.mappingProbeContext });
    await waitFor(() => expect(probeBtn).toBeEnabled());
    fireEvent.click(probeBtn);

    await waitFor(() => expect(fakeApi.probeMappingContext).toHaveBeenCalledWith('map_1'));
    await waitFor(() =>
      expect((screen.getByLabelText(t.mappingContextSize) as HTMLInputElement).value).toBe('32768'),
    );
  });

  it('toggles a mapping status with a status-only PATCH', async () => {
    const { updatedMappings } = renderSection({
      mappings: [makeMapping({ id: 'map_1', status: 'active' })],
    });
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    fireEvent.click(await screen.findByRole('button', { name: t.tokenActionDisable }));

    await waitFor(() => expect(updatedMappings).toHaveLength(1));
    expect(updatedMappings[0].body).toEqual({ status: 'disabled' });
    expect(await screen.findByText(t.statusDisabled)).toBeInTheDocument();
  });

  it('shares ONE copy of the rows with the specs tab -- no refetch, no stale name', async () => {
    const { updatedMappings, mappingsCallCount } = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-model' })],
      specsByMappingId: { map_1: makeSpec({ configured: true, mapping_id: 'map_1' }) },
    });
    await screen.findByText('gw-model');
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    fireEvent.click(await screen.findByRole('button', { name: t.mappingEdit }));
    await screen.findByLabelText(t.mappingGatewayName);
    fireEvent.change(screen.getByLabelText(t.mappingGatewayName), {
      target: { value: 'gw-renamed' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.mappingSave }));
    await waitFor(() => expect(updatedMappings).toHaveLength(1));

    // BEHAVIOURAL: the specs table beside it joins against the same rows, so
    // the rename is there immediately -- and no second GET was needed to get
    // it there. Both halves fail if the tab keeps its own copy of the list.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
    expect(await screen.findByText('gw-renamed')).toBeInTheDocument();
    expect(mappingsCallCount()).toBe(1);
  });

  it('reports a gateway-name conflict and keeps the form open', async () => {
    const { fakeApi } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
    });
    await screen.findByText('gw-model');
    fakeApi.updateMapping.mockRejectedValueOnce(
      new PortalApiError(409, 'mapping.gateway_name_conflict', 'taken'),
    );
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    fireEvent.click(await screen.findByRole('button', { name: t.mappingEdit }));
    await screen.findByLabelText(t.mappingGatewayName);
    fireEvent.change(screen.getByLabelText(t.mappingGatewayName), { target: { value: 'taken' } });
    fireEvent.click(screen.getByRole('button', { name: t.mappingSave }));

    // This tab is now the ONLY place an existing mapping's gateway name can be
    // renamed, so its 409 has to be readable here.
    expect(
      await screen.findByText(t.errorMappingGatewayNameConflict, { exact: false }),
    ).toBeInTheDocument();
    expect(screen.getByLabelText(t.mappingGatewayName)).toBeInTheDocument();
  });

  it('stays writable in file mode, where every other tab is read-only', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      report: fileModeReport({ specs: [] }),
    });
    await screen.findByText(t.runtimeManagedLocally);
    // Existing behaviour: no spec create button in file mode.
    expect(screen.queryByRole('button', { name: t.runtimeSpecCreate })).toBeNull();

    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    // DELIBERATE non-gating: a mapping is a gateway ROUTE and exists whether or
    // not the agent manages its processes from a local file, so taking a model
    // out of service must stay possible here. ADR-029's "no write control
    // before its own GET" governs full-document PUTs; the mapping PATCH merges.
    expect(await screen.findByRole('button', { name: t.mappingEdit })).toBeEnabled();
    expect(screen.getByRole('button', { name: t.tokenActionDisable })).toBeEnabled();
  });
});

/**
 * The other half of the same boundary: the launch-spec form stops pretending to
 * own the two mapping fields it never wrote through its own endpoint.
 */
describe('RuntimeAdminSection spec form ownership', () => {
  it('locks the gateway model name on EDIT and drops the status select entirely', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: makeSpec({ configured: true, mapping_id: 'map_1' }) },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    // Await something that proves the form rendered before asserting a NEGATIVE.
    await screen.findByLabelText(t.runtimeSpecBinary);

    expect(document.querySelector('#runtime-spec-gateway-name')).toHaveAttribute('readonly');
    expect(screen.getByText(t.runtimeSpecGatewayNameReadOnly)).toBeInTheDocument();
    // The application model name is the spec's `upstream_model`; this form owns it.
    expect(document.querySelector('#runtime-spec-app-name')).not.toHaveAttribute('readonly');
    // By ID, not by the `t.tableStatus` label: that string also labels the
    // specs table's live-state column and the mapping tab's status column.
    expect(document.querySelector('#runtime-spec-status')).toBeNull();
  });

  it('sends ONLY the application model name to the mapping on a spec edit', async () => {
    const { updatedMappings, putSpecs } = renderSection({
      mappings: [
        makeMapping({ id: 'map_1', gateway_model_name: 'gw-model', app_model_name: 'app-old' }),
      ],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, mapping_id: 'map_1', binary: '/usr/bin/old' }),
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/new' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    // BEHAVIOURAL: one key. The gateway name is read-only here and the status
    // is not shown at all -- a form does not send a field it does not let you
    // edit, or it silently reverts whatever the other screen just did.
    expect(updatedMappings[0].body).toEqual({ app_model_name: 'app-old' });
  });

  it('does NOT re-enable a disabled mapping when only the launch config changes', async () => {
    const { updatedMappings } = renderSection({
      mappings: [makeMapping({ id: 'map_1', status: 'disabled' })],
      specsByMappingId: {
        map_1: makeSpec({ configured: true, mapping_id: 'map_1', binary: '/usr/bin/old' }),
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/new' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(updatedMappings).toHaveLength(1));
    // THE regression guard. `status` defaults to 'active' in this component,
    // so leaving the key in the body while removing the control would PATCH a
    // deliberately disabled model back into service on the next spec save --
    // no error, no diff, and no column on the specs tab that contradicts it.
    // Survives the future cleanup that deletes the hydration line as dead code.
    expect(Object.prototype.hasOwnProperty.call(updatedMappings[0].body, 'status')).toBe(false);
    // ...and it is still disabled on the tab that owns that field.
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeMappingTab }));
    expect(await screen.findByText(t.statusDisabled)).toBeInTheDocument();
  });

  it('derives the gateway model name from the app model name on CREATE', async () => {
    const { created } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));

    // CREATE has NO separate gateway field. The operator enters only the
    // application model name; the gateway name is DERIVED from it (== app name),
    // exactly as model discovery seeds a new mapping for an ordinary application
    // (GatewayModelName == AppModelName == the discovered name). A distinct
    // gateway alias is set LATER on the Modell-Zuordnung tab's edit, where the
    // gateway name is editable -- the discovery-then-rename flow. So the form
    // carries one rule here, not a create/edit special case.
    expect(document.querySelector('#runtime-spec-gateway-name')).toBeNull();
    expect(screen.queryByLabelText(t.mappingGatewayName)).toBeNull();
    // The app model name IS present, and it is the only required model field.
    expect(document.querySelector('#runtime-spec-app-name')).toHaveAttribute('required');
    // The status select stays gone: the mapping owns status and the spec PUT has
    // no such field.
    expect(document.querySelector('#runtime-spec-status')).toBeNull();

    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(created).toHaveLength(1));
    // The BODY the fake actually received -- gateway == app, both the app value,
    // and no status (CreateMapping normalises an absent status to active).
    // Asserting the recorded body rather than a re-derivation is deliberate: an
    // earlier round found a fake that hid the very bug its test named.
    expect(created[0]).toEqual({ gateway_model_name: 'app-new', app_model_name: 'app-new' });
  });
});

// ===========================================================================
// D4: the VRAM benchmark REPORTS a number; the operator applies it
// ===========================================================================
//
// The run writes neither VRAM field -- not `vram_measured_mb` (agent-owned,
// and a breach of a GPU budget by a MEASURED value is terminal) and not
// `vram_estimate_mb` (operator-owned, and a machine number in a field whose
// whole meaning is "what the operator declares" takes the decision away from
// them). What the portal owes instead is an affordance that FILLS the
// operator's own field, next to it, leaving the save to them.
//
// Every test below is one way that affordance could quietly betray that rule:
// fill the wrong row, fill the wrong field, save by itself, or offer a number
// where the run produced none.
describe('RuntimeAdminSection per-GPU apply of a VRAM measurement (D4)', () => {
  function vramItem(over: Partial<VRAMGPUItemDTO> = {}): VRAMGPUItemDTO {
    return { index: 0, baseline_used_mb: 1024, attributable: true, ...over };
  }

  function vramHistoryRun(
    gpus: VRAMGPUItemDTO[],
    reportOver: Partial<VRAMReportDTO> = {},
    runOver: Partial<BenchmarkRunDTO> = {},
  ): BenchmarkRunDTO {
    return {
      id: 'run_vram',
      mapping_id: 'map_1',
      server_id: 'srv_1',
      created_at: '2026-09-01T10:00:00Z',
      gen_tokens_per_second: 0,
      prompt_tokens_per_second: 0,
      load_time_ms: 0,
      context_size: 0,
      error: '',
      kind: 'vram',
      vram: { isolated: true, gpus, ...reportOver },
      ...runOver,
    };
  }

  // Two declared cards, so "filled the right row" is a question the DOM can
  // answer: index 0 has nothing declared yet, index 1 carries an estimate and
  // an agent measurement of its own.
  const twoCardSpec = () =>
    fullSpec({
      gpus: [
        { vendor: '', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 },
        { vendor: '', index: 1, vram_estimate_mb: 22000, vram_measured_mb: 21500 },
      ],
    });

  async function openSpecEdit(opts: Parameters<typeof renderSection>[0]) {
    const rendered = renderSection(opts);
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    return rendered;
  }

  const vramField = (idx: number) =>
    screen.getByLabelText(t.runtimeSpecVram, {
      selector: `#runtime-spec-gpu-vram-${idx}`,
    }) as HTMLInputElement;

  it('fills THIS row’s estimate field, touches nothing else, and saves nothing', async () => {
    const { fakeApi, putSpecs } = await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      mappingBenchmarks: vi.fn(async () => [
        vramHistoryRun([
          vramItem({ index: 0, delta_mb: 22528 }),
          vramItem({ index: 1, delta_mb: 4096 }),
        ]),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });

    // One read-only benchmark number per row, each matched to its own GPU index.
    const numbers = (await screen.findAllByLabelText(
      t.runtimeSpecVramBenchmark,
    )) as HTMLInputElement[];
    expect(numbers.map((el) => el.value)).toEqual(['22528', '4096']);

    fireEvent.click(screen.getAllByRole('button', { name: t.runtimeSpecVramApply })[1]);

    // The SECOND row's estimate, and only it.
    expect(vramField(1).value).toBe('4096');
    expect(vramField(0).value).toBe('0');
    // Not the GPU index, and not the agent's own measurement beside it.
    expect(
      (screen.getAllByLabelText(t.runtimeSpecGpuIndex) as HTMLInputElement[]).map((el) => el.value),
    ).toEqual(['0', '1']);
    expect(screen.getByText(`${t.runtimeSpecVramMeasured}: 21500 MB`)).toBeInTheDocument();
    // FILLS, does not write: the operator still has to save.
    expect(fakeApi.putRuntimeSpec).not.toHaveBeenCalled();
    expect(putSpecs).toHaveLength(0);

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.gpus).toEqual([
      { vendor: '', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 },
      // The applied number landed in the ESTIMATE. `vram_measured_mb` still
      // carries the agent's value (the backend ignores it on write anyway) --
      // the affordance must never move a number into the agent's column.
      { vendor: '', index: 1, vram_estimate_mb: 4096, vram_measured_mb: 21500 },
    ]);
  });

  it('renders the benchmark number read-only and leaves the estimate editable', async () => {
    await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      mappingBenchmarks: vi.fn(async () => [
        vramHistoryRun([vramItem({ index: 0, delta_mb: 22528 })]),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });

    const benchmarkNumber = await screen.findByLabelText(t.runtimeSpecVramBenchmark);
    // `Field`'s readOnly prop, not `inputProps={{readOnly:true}}`: it also
    // strips the editable outline, and the marker is what jsdom can see.
    expect(benchmarkNumber).toHaveAttribute('readonly');
    expect(benchmarkNumber.closest('[data-readonly="true"]')).not.toBeNull();
    // The operator's own field is untouched by that treatment.
    expect(vramField(0)).not.toHaveAttribute('readonly');
    expect(vramField(0).closest('[data-readonly="true"]')).toBeNull();
    // And the hint says what Apply does, so "applied" is never read as "saved".
    expect(screen.getByText(t.runtimeSpecVramApplyHint)).toBeInTheDocument();
    expect(screen.getByText(new RegExp(t.runtimeSpecVramBenchmarkFrom))).toBeInTheDocument();
  });

  it('names which of the two reported numbers it would fill', async () => {
    // No delta (an agent-measured-only result): the fallback is offered, and
    // labelled as the agent's per-process measurement rather than as a delta.
    await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      mappingBenchmarks: vi.fn(async () => [
        vramHistoryRun([vramItem({ index: 0, delta_mb: 0, measured_mb: 21000 })]),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });

    const benchmarkNumber = (await screen.findByLabelText(
      t.runtimeSpecVramBenchmark,
    )) as HTMLInputElement;
    expect(benchmarkNumber.value).toBe('21000');
    expect(screen.getByText(t.runtimeSpecVramBenchmarkSourceMeasured)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecVramBenchmarkSourceDelta)).not.toBeInTheDocument();
  });

  it('names the DELTA when both numbers exist, and fills that one', async () => {
    // The other half of the two-value source vocabulary, which was only ever
    // asserted ABSENT: with no test rendering it, a ternary stuck on the
    // measured branch would label a delta as the agent's per-process figure
    // and pass. The two are not the same quantity, so the label is what tells
    // the operator which one they are about to save.
    await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      mappingBenchmarks: vi.fn(async () => [
        vramHistoryRun([vramItem({ index: 0, delta_mb: 22528, measured_mb: 21000 })]),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });

    const benchmarkNumber = (await screen.findByLabelText(
      t.runtimeSpecVramBenchmark,
    )) as HTMLInputElement;
    expect(benchmarkNumber.value).toBe('22528');
    expect(screen.getByText(t.runtimeSpecVramBenchmarkSourceDelta)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecVramBenchmarkSourceMeasured)).not.toBeInTheDocument();
  });

  it('offers nothing for a GPU the run reached no number for', async () => {
    await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      mappingBenchmarks: vi.fn(async () => [
        // Index 1 measured 0, i.e. UNKNOWN -- and index 2 is not a row here.
        vramHistoryRun([
          vramItem({ index: 0, delta_mb: 22528 }),
          vramItem({ index: 1, delta_mb: 0, measured_mb: 0 }),
          vramItem({ index: 2, delta_mb: 8192 }),
        ]),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });

    await screen.findByLabelText(t.runtimeSpecVramBenchmark);
    // Exactly one apply, on the one row with a real number. A zero must never
    // reach a field: 0 means UNKNOWN, not "this model is free".
    expect(screen.getAllByRole('button', { name: t.runtimeSpecVramApply })).toHaveLength(1);
    expect(screen.getAllByLabelText(t.runtimeSpecVramBenchmark)).toHaveLength(1);
    expect(vramField(1).value).toBe('22000');
  });

  it('offers nothing at all when the newest run reached no result', async () => {
    await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      mappingBenchmarks: vi.fn(async () => [
        // The row carries a POSITIVE per-GPU number as well as the reason, so
        // what rejects it is the `inconclusive` gate itself. With `gpus: []`
        // the "at least one applicable number" gate rejects it either way and
        // this test would pass with the reason check deleted -- and the reason
        // vocabulary is persisted, so this portal decodes rows written by
        // other builds and each gate must hold on the payload alone.
        vramHistoryRun([vramItem({ index: 0, delta_mb: 22528 })], {
          inconclusive: 'already_resident',
        }),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });

    await screen.findByLabelText(t.runtimeSpecBinary);
    // An inconclusive run is NOT a measurement of 0: there is no number, so
    // there is no affordance and no field showing one.
    expect(screen.queryByRole('button', { name: t.runtimeSpecVramApply })).not.toBeInTheDocument();
    expect(screen.queryByLabelText(t.runtimeSpecVramBenchmark)).not.toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecVramApplyHint)).not.toBeInTheDocument();
    expect(vramField(0).value).toBe('0');
  });

  it('offers nothing when the run could not prove its isolation', async () => {
    await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      mappingBenchmarks: vi.fn(async () => [
        vramHistoryRun([vramItem({ index: 0, delta_mb: 22528 })], { isolated: false }),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });

    await screen.findByLabelText(t.runtimeSpecBinary);
    expect(screen.queryByRole('button', { name: t.runtimeSpecVramApply })).not.toBeInTheDocument();
  });

  it('survives a history read that fails, and offers nothing', async () => {
    // The affordance is a bonus, not a precondition: a failed GET must not
    // break the form an operator opened to edit their launch config.
    await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      mappingBenchmarks: vi.fn(async () => {
        throw new Error('history unavailable');
      }) as unknown as PortalApi['mappingBenchmarks'],
    });

    expect(await screen.findByLabelText(t.runtimeSpecBinary)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.runtimeSpecVramApply })).not.toBeInTheDocument();
  });

  // F8: an index is not an identity. The run records a card fingerprint for
  // exactly one reason -- catching a renumbering between the measurement and
  // the moment an operator adopts the number -- and until this comparison
  // existed the value was written, shipped through the DTO and read by
  // nothing, while the history table still named the UUID it had captured.
  const nvidiaCard = (index: number, uuid: string) => ({
    index,
    name: 'NVIDIA RTX 6000',
    uuid,
    memory_total_bytes: 24576 * 1048576,
  });

  it('withholds the number when the card at this index is not the one measured', async () => {
    await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      // The run measured GPU-abc at index 1; a driver reset has since put
      // GPU-bbb there.
      hardware: makeHardware([nvidiaCard(0, 'GPU-aaa'), nvidiaCard(1, 'GPU-bbb')]),
      mappingBenchmarks: vi.fn(async () => [
        vramHistoryRun([
          vramItem({ index: 0, delta_mb: 22528, fingerprint: 'GPU-aaa', fingerprint_kind: 'uuid' }),
          vramItem({ index: 1, delta_mb: 21500, fingerprint: 'GPU-abc', fingerprint_kind: 'uuid' }),
        ]),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });

    await screen.findByLabelText(t.runtimeSpecVramBenchmark);
    // Row 0 still matches, so it keeps its offer; row 1 loses it entirely --
    // no number on screen to be read as this card's cost, and no button to
    // put a foreign card's 21500 MB into the admission arithmetic.
    expect(screen.getAllByRole('button', { name: t.runtimeSpecVramApply })).toHaveLength(1);
    expect(
      (screen.getAllByLabelText(t.runtimeSpecVramBenchmark) as HTMLInputElement[]).map(
        (el) => el.value,
      ),
    ).toEqual(['22528']);
    expect(screen.queryByText('21500')).not.toBeInTheDocument();
    expect(vramField(1).value).toBe('22000');
    // And it SAYS so, naming both cards: "which card was it then, and which
    // is it now" is the operator's next question.
    expect(screen.getByText(t.runtimeSpecVramCardDrift)).toBeInTheDocument();
    expect(screen.getByText(`${t.runtimeGpuDriftExpected}: GPU-abc`)).toBeInTheDocument();
    expect(screen.getByText(`${t.runtimeGpuDriftCurrent}: GPU-bbb`)).toBeInTheDocument();
  });

  it('names the comparison it actually made when the card still matches', async () => {
    await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      hardware: makeHardware([nvidiaCard(0, 'GPU-aaa'), nvidiaCard(1, 'GPU-bbb')]),
      mappingBenchmarks: vi.fn(async () => [
        vramHistoryRun([
          vramItem({ index: 0, delta_mb: 22528, fingerprint: 'GPU-aaa', fingerprint_kind: 'uuid' }),
        ]),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });

    await screen.findByLabelText(t.runtimeSpecVramBenchmark);
    expect(screen.getByRole('button', { name: t.runtimeSpecVramApply })).toBeInTheDocument();
    expect(screen.getByText(t.runtimeSpecVramCardVerifiedUuid)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecVramCardUnverifiable)).not.toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecVramCardDrift)).not.toBeInTheDocument();
  });

  it('says CANNOT VERIFY, not "verified", when there was no identifier to compare', async () => {
    // GPUSample.UUID needs NVIDIA or AMD with rocm-smi 4.x, so an empty
    // fingerprint is the normal case on Apple and older-AMD hosts, which the
    // delta strategy exists for.
    // The offer stands there -- withholding it would kill the feature on
    // those hosts -- but it must not borrow the verified sentence.
    await openSpecEdit({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: twoCardSpec() },
      hardware: makeHardware([{ index: 0, name: '', memory_total_bytes: 0 }]),
      mappingBenchmarks: vi.fn(async () => [
        vramHistoryRun([vramItem({ index: 0, delta_mb: 22528 })]),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });

    await screen.findByLabelText(t.runtimeSpecVramBenchmark);
    expect(screen.getByRole('button', { name: t.runtimeSpecVramApply })).toBeInTheDocument();
    expect(screen.getByText(t.runtimeSpecVramCardUnverifiable)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecVramCardVerifiedUuid)).not.toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecVramCardVerifiedNameTotal)).not.toBeInTheDocument();
  });

  it('offers nothing on the CREATE form, which has no measurement yet', async () => {
    const { fakeApi } = renderSection({
      mappingBenchmarks: vi.fn(async () => [
        vramHistoryRun([vramItem({ index: 0, delta_mb: 22528 })]),
      ]) as unknown as PortalApi['mappingBenchmarks'],
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecGpuAdd }));
    expect(screen.queryByRole('button', { name: t.runtimeSpecVramApply })).not.toBeInTheDocument();
    // No mapping exists yet, so there is nothing to read a history for.
    expect(fakeApi.mappingBenchmarks).not.toHaveBeenCalled();
  });
});

// RuntimeSpec Type: the explicit backend-kind select (default '' / Auto),
// the two per-type path overrides (metrics_path/context_probe_path), and the
// read-only resolved echoes (effective_type/resolved_metrics_path/
// resolved_context_probe_path) that show what the backend actually resolves
// these to -- including in Auto mode. Mirrors the API-token mode block below.
describe('RuntimeAdminSection RuntimeSpec Type + probe-path overrides', () => {
  it('defaults the Type select to Auto and renders the override + resolved-echo fields on create', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));

    const typeCombo = screen.getByRole('combobox', { name: t.runtimeSpecType });
    expect(typeCombo).toHaveTextContent(t.runtimeSpecTypeAuto);

    expect((screen.getByLabelText(t.runtimeSpecMetricsPath) as HTMLInputElement).value).toBe('');
    expect((screen.getByLabelText(t.runtimeSpecContextProbePath) as HTMLInputElement).value).toBe(
      '',
    );

    // No spec loaded yet on create, so the resolved echoes read blank -- but
    // they are still rendered, read-only.
    const effectiveField = screen.getByLabelText(t.runtimeSpecEffectiveType) as HTMLInputElement;
    expect(effectiveField).toHaveAttribute('readonly');
    expect(effectiveField.value).toBe('');
    expect(
      (screen.getByLabelText(t.runtimeSpecResolvedMetricsPath) as HTMLInputElement).value,
    ).toBe('');
    expect(
      (screen.getByLabelText(t.runtimeSpecResolvedContextProbePath) as HTMLInputElement).value,
    ).toBe('');
  });

  it('shows the resolved echoes from the loaded spec on edit', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          effective_type: 'llama_cpp',
          resolved_metrics_path: '/metrics',
          resolved_context_probe_path: '/props',
        }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);

    expect((screen.getByLabelText(t.runtimeSpecEffectiveType) as HTMLInputElement).value).toBe(
      'llama_cpp',
    );
    expect(
      (screen.getByLabelText(t.runtimeSpecResolvedMetricsPath) as HTMLInputElement).value,
    ).toBe('/metrics');
    expect(
      (screen.getByLabelText(t.runtimeSpecResolvedContextProbePath) as HTMLInputElement).value,
    ).toBe('/props');
  });

  it('selecting a type and typing path overrides carries all three into the spec PUT body', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });

    const typeCombo = screen.getByRole('combobox', { name: t.runtimeSpecType });
    fireEvent.mouseDown(typeCombo);
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));

    fireEvent.change(screen.getByLabelText(t.runtimeSpecMetricsPath), {
      target: { value: '/custom-metrics' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecContextProbePath), {
      target: { value: '/custom-props' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('llama_cpp');
    expect(putSpecs[0].body.metrics_path).toBe('/custom-metrics');
    expect(putSpecs[0].body.context_probe_path).toBe('/custom-props');
  });
});

// sd-server answers GET /health with 404 (measured), and the agent kills a
// child whose health path keeps failing, so selecting the type must move an
// UNTOUCHED health path to the type's default -- and must leave an edited
// one alone, the same preservation rule the application form applies on a
// type switch.
describe('RuntimeAdminSection stable_diffusion_cpp health path + args example', () => {
  it('moves an untouched health path to /v1/models when stable_diffusion_cpp is selected', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/sd-server' },
    });

    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/health',
    );

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecTypeStableDiffusionCpp }),
    );

    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/v1/models',
    );

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    // The DISPLAYED value is /v1/models (asserted above), but on CREATE an
    // untouched default is sent as '' so the backend's own per-EFFECTIVE-type
    // default decides -- which resolves to the
    // same /v1/models here, since the type is explicit rather than detected.
    expect(putSpecs[0].body.health_path).toBe('');
    expect(putSpecs[0].body.type).toBe('stable_diffusion_cpp');
  });

  it('keeps an edited health path when stable_diffusion_cpp is selected', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.runtimeSpecHealthPath), {
      target: { value: '/ready' },
    });

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecTypeStableDiffusionCpp }),
    );

    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/ready',
    );
  });

  it('moves the health path back to /health when switching away from stable_diffusion_cpp untouched', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecTypeStableDiffusionCpp }),
    );
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/v1/models',
    );

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/health',
    );
  });

  // Auto has no known default: the form cannot detect the kind from `binary`,
  // so the '/health' it shows under Auto is a guess. Moving a real default
  // onto that guess would, on an EDIT, save '/health' over a stored
  // '/v1/models' and get an sd-server child killed by its own health check.
  it('keeps /v1/models when an sd spec is switched to Auto on edit, and saves it', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          binary: '/opt/sd/sd-server',
          type: 'stable_diffusion_cpp',
          health_path: '/v1/models',
        }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/v1/models',
    );

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeAuto }));
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/v1/models',
    );

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('');
    expect(putSpecs[0].body.health_path).toBe('/v1/models');
  });

  // An empty field is sent empty and the backend's effective-type default
  // decides, so the placeholder may name only a default this form knows:
  // an explicit type's, and nothing under Auto.
  it("shows the explicit type's default as the placeholder, and none under Auto", async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    const healthPathField = () => screen.getByLabelText(t.runtimeSpecHealthPath);
    expect(healthPathField()).not.toHaveAttribute('placeholder');

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecTypeStableDiffusionCpp }),
    );
    expect(healthPathField()).toHaveAttribute('placeholder', '/v1/models');

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));
    expect(healthPathField()).toHaveAttribute('placeholder', '/health');
  });

  // The note is the type select's OWN helperText
  // (wired the way every other SelectField/Field helperText in this form
  // is), not a free-floating Typography -- so it must appear and disappear
  // together with the select itself picking up/losing an
  // aria-describedby, and it must be gone entirely for an incapable type,
  // not just unstyled.
  it('shows the sd-server note for stable_diffusion_cpp and not for llama_cpp', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));

    expect(screen.queryByText(t.runtimeSpecTypeStableDiffusionCppNote)).not.toBeInTheDocument();

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecTypeStableDiffusionCpp }),
    );
    expect(screen.getByText(t.runtimeSpecTypeStableDiffusionCppNote)).toBeInTheDocument();
    const typeCombo = screen.getByRole('combobox', { name: t.runtimeSpecType });
    const helperTextId = typeCombo.getAttribute('aria-describedby');
    expect(helperTextId).toBeTruthy();
    expect(document.getElementById(helperTextId as string)?.textContent).toBe(
      t.runtimeSpecTypeStableDiffusionCppNote,
    );

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));
    expect(screen.queryByText(t.runtimeSpecTypeStableDiffusionCppNote)).not.toBeInTheDocument();
  });

  // The examples are multi-line by nature, and testing-library's default
  // normalizer collapses whitespace -- compare the text node verbatim
  // instead (mirrors the arguments-field-contract describe block above).
  const verbatim = { normalizer: (s: string) => s };

  it('shows the sd-server argument example when stable_diffusion_cpp is selected', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));

    expect(screen.getByText(t.runtimeSpecArgsExample, verbatim)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecArgsExampleSdcpp, verbatim)).not.toBeInTheDocument();

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecTypeStableDiffusionCpp }),
    );

    expect(screen.getByText(t.runtimeSpecArgsExampleSdcpp, verbatim)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecArgsExample, verbatim)).not.toBeInTheDocument();

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));

    expect(screen.getByText(t.runtimeSpecArgsExample, verbatim)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecArgsExampleSdcpp, verbatim)).not.toBeInTheDocument();
  });
});

// On a spec's FIRST write -- a create, or an edit of a mapping that has no
// spec yet (configured: false) -- an UNTOUCHED health path must not be sent
// as the literal displayed text: the field's own default is a guess this
// form makes from the WRITABLE Type select alone, and under Auto that guess
// is always '/health', which is wrong (and lethal: the agent kills a child
// whose health path keeps 404ing) for a spec that will auto-detect to
// stable_diffusion_cpp from its binary. Sending '' instead lets the
// backend's OWN default -- keyed on the spec's EFFECTIVE type, resolved
// server-side -- decide. A later edit of a stored spec must still send the
// field as-is: a stored explicit value must never be silently re-derived
// away from what the form displays.
describe('RuntimeAdminSection health path create/edit submission', () => {
  it('sends health_path "" on create when Type is Auto, the binary is an sd-server, and the field is untouched', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    // Type stays at Auto; the health path field is never touched.
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/health',
    );

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('');
    expect(putSpecs[0].body.health_path).toBe('');
  });

  it('sends the typed value on create when the health path was edited', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecHealthPath), {
      target: { value: '/ready' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.health_path).toBe('/ready');
  });

  // Edit is offered on every row, "Delete spec" keeps the mapping, and a
  // failed create leaves a mapping without a spec for the operator to retry
  // through Edit. There the field shows the form's own fallback, not a stored
  // value, so this save is a first write like a create.
  it('sends health_path "" on a first write through EDIT (no spec yet) when Type is Auto, the binary is an sd-server, and the field is untouched', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: unconfiguredSpec('map_1') },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    fireEvent.change(await screen.findByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/health',
    );

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('');
    expect(putSpecs[0].body.health_path).toBe('');
  });

  it('sends the typed value on a first write through EDIT when the health path was edited', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: unconfiguredSpec('map_1') },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    fireEvent.change(await screen.findByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecHealthPath), {
      target: { value: '/ready' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.health_path).toBe('/ready');
  });

  it('sends the stored value as-is on an EDIT of a stored spec, never re-deriving it', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          health_path: '/health',
        }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/health',
    );

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.health_path).toBe('/health');
  });

  // "Untouched" must mean the operator never TYPED into the field, not that
  // it happens to equal a displayed default -- a type switch moves the field
  // programmatically too (F2's own preservation rule), and comparing by
  // equality confuses that move with a real edit. Here Auto's default
  // ('/health') and the field's actual content ('/v1/models', left in place
  // by the switch back to Auto per F2) simply differ, so the old
  // equality-based rule would send '/v1/models' verbatim on a first write --
  // the exact path this binary may not answer under whatever Auto detects it
  // to.
  it('sends health_path "" on create after picking an explicit type and switching back to Auto, untouched', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecTypeStableDiffusionCpp }),
    );
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/v1/models',
    );

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeAuto }));
    // F2: switching TO Auto never migrates the field -- Auto's own default is
    // only a guess, so it is left showing the explicit type's default.
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/v1/models',
    );

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('');
    expect(putSpecs[0].body.health_path).toBe('');
  });

  it('still sends a typed value on create after the same type switches, once the operator typed it', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecHealthPath), {
      target: { value: '/ready' },
    });

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecTypeStableDiffusionCpp }),
    );
    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeAuto }));

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.health_path).toBe('/ready');
  });
});

// Runtime-Spec API Token: the MODE controls only -- a mode select (default
// 'app'), a write-only token field for 'set', a rotate button for 'random',
// and the app-unset hint for 'app'. The header-source select + inherited-
// header display is covered in its own describe block below.
describe('RuntimeAdminSection API-token mode', () => {
  it('defaults api_token_mode to app in the spec PUT body (create)', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_token_mode).toBe('app');
    expect('api_token' in putSpecs[0].body).toBe(false);
  });

  it('shows the app-unset hint for mode "app" when the parent app has no token', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'app', app_api_token_set: false });

    expect(screen.getByText(t.runtimeSpecApiTokenAppUnsetHint)).toBeInTheDocument();
    // Neither of the other two modes' controls leak into the app-mode view.
    expect(screen.queryByLabelText(t.runtimeSpecApiTokenLabel)).not.toBeInTheDocument();
    expect(
      screen.queryByRole('button', { name: t.runtimeSpecApiTokenRotate }),
    ).not.toBeInTheDocument();
  });

  it('hides the app-unset hint for mode "app" once the parent app has a token', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'app', app_api_token_set: true });
    expect(screen.queryByText(t.runtimeSpecApiTokenAppUnsetHint)).not.toBeInTheDocument();
  });

  it('switching to "set" shows the write-only token field and the set/unset indicator', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({
      api_token_mode: 'app',
      api_token_set: true,
      app_api_token_set: false,
    });

    // The app-unset hint from the starting 'app' mode is showing first.
    expect(screen.getByText(t.runtimeSpecApiTokenAppUnsetHint)).toBeInTheDocument();

    const combo = screen.getByRole('combobox', { name: t.runtimeSpecApiTokenMode });
    fireEvent.mouseDown(combo);
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecApiTokenModeSet }));

    // The hint for 'app' is gone; the write-only field + indicator appear.
    expect(screen.queryByText(t.runtimeSpecApiTokenAppUnsetHint)).not.toBeInTheDocument();
    const tokenField = screen.getByLabelText(t.runtimeSpecApiTokenLabel) as HTMLInputElement;
    expect(tokenField).toHaveAttribute('type', 'password');
    // api_token_set: true on the loaded spec -> the "gesetzt" indicator + the
    // set placeholder (never the value itself -- the field starts empty).
    expect(tokenField.value).toBe('');
    expect(tokenField.placeholder).toBe(t.runtimeSpecApiTokenSetPlaceholder);
    expect(screen.getByText(t.runtimeSpecApiTokenSetIndicator)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecApiTokenUnsetIndicator)).not.toBeInTheDocument();

    // Wiring: a typed value replaces the token on save.
    fireEvent.change(tokenField, { target: { value: 'sk-new-token' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_token_mode).toBe('set');
    expect(putSpecs[0].body.api_token).toBe('sk-new-token');
  });

  it('shows the unset indicator for "set" mode when no spec-level token is stored', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'set', api_token_set: false });
    expect(screen.getByText(t.runtimeSpecApiTokenUnsetIndicator)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecApiTokenSetIndicator)).not.toBeInTheDocument();
    // Nothing stored yet, so there is no clear affordance to offer.
    expect(
      screen.queryByRole('button', { name: t.runtimeSpecApiTokenClear }),
    ).not.toBeInTheDocument();
  });

  it('omits api_token on an untouched "set"-mode save (keeps the stored token)', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({
      api_token_mode: 'set',
      api_token_set: true,
    });

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_token_mode).toBe('set');
    expect('api_token' in putSpecs[0].body).toBe(false);
  });

  it('sends api_token: "" after the Clear affordance is used', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({
      api_token_mode: 'set',
      api_token_set: true,
    });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecApiTokenClear }));
    // The clear affordance itself disappears once the field reads as cleared
    // (mirrors ApplicationSection's own token field).
    expect(
      screen.queryByRole('button', { name: t.runtimeSpecApiTokenClear }),
    ).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_token).toBe('');
  });

  it('switching to "random" shows the rotate button and no plaintext token field', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({ api_token_mode: 'app' });

    const combo = screen.getByRole('combobox', { name: t.runtimeSpecApiTokenMode });
    fireEvent.mouseDown(combo);
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecApiTokenModeRandom }));

    // The rotate affordance is there; nothing that could show or accept a
    // plaintext value is -- the random-mode token is never readable, only
    // rotatable.
    const rotateButton = screen.getByRole('button', { name: t.runtimeSpecApiTokenRotate });
    expect(rotateButton).toBeInTheDocument();
    expect(screen.queryByLabelText(t.runtimeSpecApiTokenLabel)).not.toBeInTheDocument();
    expect(document.querySelector('input[type="password"]')).not.toBeInTheDocument();
    expect(screen.getByText(t.runtimeSpecApiTokenRandomHint)).toBeInTheDocument();

    // Clicking it does not save immediately -- it only arms the next save.
    fireEvent.click(rotateButton);
    expect(putSpecs).toHaveLength(0);
    expect(screen.getByText(t.runtimeSpecApiTokenRotatePending)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_token_mode).toBe('random');
    expect(putSpecs[0].body.api_token_rotate).toBe(true);
    expect('api_token' in putSpecs[0].body).toBe(false);
  });

  it('does not send api_token_rotate when leaving "random" mode before saving', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({ api_token_mode: 'app' });

    let combo = screen.getByRole('combobox', { name: t.runtimeSpecApiTokenMode });
    fireEvent.mouseDown(combo);
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecApiTokenModeRandom }));
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecApiTokenRotate }));

    // Switch away from 'random' before saving: the armed rotate must not
    // silently reappear, and must not be sent for a mode it no longer applies to.
    combo = screen.getByRole('combobox', { name: t.runtimeSpecApiTokenMode });
    fireEvent.mouseDown(combo);
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecApiTokenModeOff }));

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_token_mode).toBe('off');
    expect('api_token_rotate' in putSpecs[0].body).toBe(false);
  });
});

// Runtime-Spec API Token header source: which header CARRIES the token from
// the mode block above -- inherit the app's own header (default) or set a
// per-mapping custom one, with a warning that a custom header must match
// what the backend actually expects. Hidden entirely under mode 'off'.
describe('RuntimeAdminSection API-token header source', () => {
  it('shows the Bearer default when the parent app has no header override', async () => {
    await openApiTokenSpecEdit({
      api_token_mode: 'set',
      api_token_header_source: 'app',
      app_api_token_header: '',
    });

    expect(
      (screen.getByLabelText(t.runtimeSpecApiTokenHeaderInheritedLabel) as HTMLInputElement).value,
    ).toBe(t.runtimeSpecApiTokenHeaderDefault);
  });

  it("shows the app's own header name once it has one", async () => {
    await openApiTokenSpecEdit({
      api_token_mode: 'set',
      api_token_header_source: 'app',
      app_api_token_header: 'X-Api-Key',
    });

    expect(
      (screen.getByLabelText(t.runtimeSpecApiTokenHeaderInheritedLabel) as HTMLInputElement).value,
    ).toBe('X-Api-Key');
  });

  it('falls back to the parent application’s own header on CREATE (no spec yet)', async () => {
    renderSection({ application: { ...application, api_token_header: 'X-From-App' } });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    await screen.findByLabelText(t.runtimeSpecBinary);

    expect(
      (screen.getByLabelText(t.runtimeSpecApiTokenHeaderInheritedLabel) as HTMLInputElement).value,
    ).toBe('X-From-App');
  });

  it('switching to "custom" hides the inherited display and shows the free-text field', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'set', api_token_header_source: 'app' });

    const combo = screen.getByRole('combobox', { name: t.runtimeSpecApiTokenHeaderSource });
    fireEvent.mouseDown(combo);
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecApiTokenHeaderSourceCustom }),
    );

    expect(
      screen.queryByLabelText(t.runtimeSpecApiTokenHeaderInheritedLabel),
    ).not.toBeInTheDocument();
    const headerField = screen.getByLabelText(t.runtimeSpecApiTokenHeaderLabel) as HTMLInputElement;
    expect(headerField.value).toBe('');
    expect(headerField.placeholder).toBe('Authorization: Bearer');
    // No mismatch warning yet: an empty custom header round-trips to the same
    // Bearer default the 'app' source would show.
    expect(screen.queryByText(t.runtimeSpecApiTokenHeaderMismatchWarning)).not.toBeInTheDocument();
  });

  it('renders the mismatch warning once a non-empty custom header is typed', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'set', api_token_header_source: 'app' });

    const combo = screen.getByRole('combobox', { name: t.runtimeSpecApiTokenHeaderSource });
    fireEvent.mouseDown(combo);
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecApiTokenHeaderSourceCustom }),
    );

    fireEvent.change(screen.getByLabelText(t.runtimeSpecApiTokenHeaderLabel), {
      target: { value: 'X-Custom-Auth' },
    });

    expect(screen.getByText(t.runtimeSpecApiTokenHeaderMismatchWarning)).toBeInTheDocument();
  });

  it('sends the header source + custom header in the spec PUT body', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({
      api_token_mode: 'set',
      api_token_header_source: 'app',
    });

    const combo = screen.getByRole('combobox', { name: t.runtimeSpecApiTokenHeaderSource });
    fireEvent.mouseDown(combo);
    fireEvent.click(
      await screen.findByRole('option', { name: t.runtimeSpecApiTokenHeaderSourceCustom }),
    );
    fireEvent.change(screen.getByLabelText(t.runtimeSpecApiTokenHeaderLabel), {
      target: { value: 'X-Custom-Auth' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_token_header_source).toBe('custom');
    expect(putSpecs[0].body.api_token_header).toBe('X-Custom-Auth');
  });

  it('hides the whole header block when mode is "off"', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'off' });

    expect(
      screen.queryByRole('combobox', { name: t.runtimeSpecApiTokenHeaderSource }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByLabelText(t.runtimeSpecApiTokenHeaderInheritedLabel),
    ).not.toBeInTheDocument();
    expect(screen.queryByLabelText(t.runtimeSpecApiTokenHeaderLabel)).not.toBeInTheDocument();
  });
});

describe('RuntimeAdminSection API-token backend hints', () => {
  it('shows the per-backend variable table whenever mode is not "off"', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'set' });

    expect(screen.getByText(t.runtimeSpecApiTokenBackendHint)).toBeInTheDocument();
    expect(screen.getByText(t.runtimeSpecApiTokenRowVllmEnv)).toBeInTheDocument();
    expect(screen.getByText(t.runtimeSpecApiTokenRowLlamaCppEnv)).toBeInTheDocument();
    expect(screen.getByText(t.runtimeSpecApiTokenRowTgiEnv)).toBeInTheDocument();
    // Args column is marked readable -- the whole point of the warning below.
    expect(screen.getAllByText(t.runtimeSpecApiTokenArgsReadableMark)).toHaveLength(4);
  });

  it('shows the loud Args-leak warning only while ${API_TOKEN} sits in the Args field', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'set' });
    expect(screen.queryByText(t.runtimeSpecApiTokenArgsLeakWarning)).not.toBeInTheDocument();

    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '--api-key\n${API_TOKEN}' },
    });
    expect(await screen.findByText(t.runtimeSpecApiTokenArgsLeakWarning)).toBeInTheDocument();

    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '--api-key\nsome-other-value' },
    });
    expect(screen.queryByText(t.runtimeSpecApiTokenArgsLeakWarning)).not.toBeInTheDocument();
  });

  it('shows the structural unsupported-backend note whenever mode is not "off" -- a general note, not keyed off app.Type', async () => {
    // A runtime spec's application is always 'server_agent' -- that field
    // carries no signal about the child model server -- so this note must
    // render regardless, unlike a per-app.Type switch would.
    await openApiTokenSpecEdit({ api_token_mode: 'random' });

    expect(screen.getByText(t.runtimeSpecApiTokenBackendBanner)).toBeInTheDocument();
  });

  it('additionally highlights Ollama by name when the binary path names it', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'set', binary: '/usr/local/bin/ollama' });

    expect(
      screen.getByText(t.runtimeSpecApiTokenBackendBannerOllamaHint, { exact: false }),
    ).toBeInTheDocument();
  });

  it('additionally highlights llama-swap by name when the binary path names it', async () => {
    await openApiTokenSpecEdit({ api_token_mode: 'set', binary: '/opt/bin/llama-swap' });

    expect(
      screen.getByText(t.runtimeSpecApiTokenBackendBannerLlamaSwapHint, { exact: false }),
    ).toBeInTheDocument();
  });

  it('hides the hint table, the Args warning, and the backend note when mode is "off"', async () => {
    await openApiTokenSpecEdit({
      api_token_mode: 'off',
      // Args carries the leak trigger too, to prove the whole block -- not
      // just the mode-gated bits above it -- is gone under "off".
      args: ['--api-key', '${API_TOKEN}'],
    });

    expect(screen.queryByText(t.runtimeSpecApiTokenBackendHint)).not.toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecApiTokenRowVllmEnv)).not.toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecApiTokenArgsLeakWarning)).not.toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecApiTokenBackendBanner)).not.toBeInTheDocument();
  });
});

// Responses live timings on the launch-spec surface (issue #81 part 2, design
// D10). This form's capability signal is the WRITABLE Type select, which is
// the first branch of routing.EffectiveRuntimeSpecType; only "Auto" falls
// through to the binary-basename detection, which is Go-only and is the one
// case this form answers "unknown".
describe('RuntimeAdminSection responses live timings', () => {
  it('shows the Auto caption on create and no tick, because the kind is not known yet', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect(screen.getByRole('checkbox', { name: t.applicationLiveTimings })).not.toBeChecked();
    expect(screen.getByText(t.applicationLiveTimingsAutoNote)).toBeInTheDocument();
  });

  it('ticks the box once Type is set to llama_cpp, and hides it for an incapable Type', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));
    // Nothing was ticked by hand: with a known-capable kind and no opinion,
    // what the backend will apply on a first write is ON, so the box says so.
    expect(screen.getByRole('checkbox', { name: t.applicationLiveTimings })).toBeChecked();

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeOllama }));
    expect(
      screen.queryByRole('checkbox', { name: t.applicationLiveTimings }),
    ).not.toBeInTheDocument();
    expect(screen.getByText(t.applicationLiveTimingsUnsupportedNote)).toBeInTheDocument();
  });

  it('hydrates the box from a CONFIGURED spec, and treats an unconfigured one as no opinion', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          type: 'llama_cpp',
          binary: '/usr/bin/llama-server',
          responses_live_timings_enabled: false,
        }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    expect(screen.getByRole('checkbox', { name: t.applicationLiveTimings })).not.toBeChecked();
    cleanup();

    // Edit is deliberately ungated and is reachable on a mapping with NO spec
    // row. That document's `false` is a ZERO VALUE, not an operator decision:
    // hydrating it would make this form's FIRST write send an explicit false
    // and lose the llama.cpp create default. The document carries no type, so
    // the operator picks llama.cpp here, which is what shows that default.
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: unconfiguredSpec('map_1') },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));
    expect(screen.getByRole('checkbox', { name: t.applicationLiveTimings })).toBeChecked();
  });
});

describe('RuntimeAdminSection responses live timings body', () => {
  it('omits the key on an untouched Auto create, so the backend applies the detected kind default', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    // Sending `false` here would be the defect: the backend's first-write
    // default for a llama-server binary is ON, and this form cannot detect
    // that basename itself.
    expect('responses_live_timings_enabled' in putSpecs[0].body).toBe(false);
  });

  it('sends an explicit value once the operator states one under Auto', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.click(screen.getByRole('checkbox', { name: t.applicationLiveTimings }));
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.responses_live_timings_enabled).toBe(true);
  });

  it('sends the value for an explicit llama_cpp Type', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeLlamaCpp }));
    fireEvent.click(screen.getByRole('checkbox', { name: t.applicationLiveTimings })); // untick
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.responses_live_timings_enabled).toBe(false);
  });

  // THE BLOCKER THIS FORM MUST NOT BE ABLE TO BUILD, and it is the same one
  // the application form has: buildSpecBody is a FULL-DOCUMENT upsert that
  // restates `type` on every save, and putRuntimeSpec refuses an explicit
  // true against an incapable effective kind with 400
  // runtime_spec.responses_live_timings_unsupported BEFORE any store write --
  // so the whole save fails. Omitting is what the backend normalises: it
  // clears a stored true whose document can no longer honour it.
  it('omits the key when the operator retypes a live-timings spec to an incapable kind', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          type: 'llama_cpp',
          binary: '/usr/bin/llama-server',
          responses_live_timings_enabled: true,
        }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    expect(screen.getByRole('checkbox', { name: t.applicationLiveTimings })).toBeChecked();

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    fireEvent.click(await screen.findByRole('option', { name: t.runtimeSpecTypeOllama }));
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('ollama');
    expect('responses_live_timings_enabled' in putSpecs[0].body).toBe(false);
  });
});

async function pickFlavorFormType(name: string) {
  fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
  fireEvent.click(await screen.findByRole('option', { name }));
}

async function pickFlavorFormMode(label: string, name: string) {
  fireEvent.mouseDown(screen.getByRole('combobox', { name: label }));
  fireEvent.click(await screen.findByRole('option', { name }));
}

async function openFlavorSpecEdit(spec: Partial<RuntimeSpec>, parent?: PortalApplication) {
  const rendered = renderSection({
    mappings: [makeMapping({ id: 'map_1' })],
    specsByMappingId: { map_1: makeSpec({ configured: true, mapping_id: 'map_1', ...spec }) },
    application: parent,
  });
  await screen.findByText('gw-model');
  fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
  await screen.findByLabelText(t.runtimeSpecBinary);
  return rendered;
}

function flavorBoxes() {
  return {
    openai: screen.getByRole('checkbox', { name: 'openai' }),
    anthropic: screen.getByRole('checkbox', { name: 'anthropic' }),
    images: screen.getByRole('checkbox', { name: t.applicationFlavorOpenaiImages }),
    audio: screen.getByRole('checkbox', { name: t.applicationFlavorOpenaiAudio }),
  };
}

// The warnings banner is hidden while the form is open, so the form states the
// two flavor warnings of RuntimeWarnings itself, under the flavor controls.
describe('RuntimeAdminSection launch-spec flavor hints', () => {
  it('warns about a ticked flavor the application does not declare, and only then', async () => {
    renderSection({ application: { ...application, api_flavors: ['openai', 'anthropic'] } });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect(screen.queryByText(t.runtimeSpecFlavorsNotOnApplicationHint)).not.toBeInTheDocument();

    fireEvent.click(flavorBoxes().images);
    expect(screen.getByText(t.runtimeSpecFlavorsNotOnApplicationHint)).toBeInTheDocument();

    fireEvent.click(flavorBoxes().images);
    expect(screen.queryByText(t.runtimeSpecFlavorsNotOnApplicationHint)).not.toBeInTheDocument();
  });

  it('does not warn about a ticked flavor the application declares', async () => {
    renderSection({
      application: { ...application, api_flavors: ['openai', 'anthropic', 'openai_images'] },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.click(flavorBoxes().images);
    expect(screen.queryByText(t.runtimeSpecFlavorsNotOnApplicationHint)).not.toBeInTheDocument();
  });

  it('warns when the switch to sd ticks openai_images under a parent without it', async () => {
    renderSection({ application: { ...application, api_flavors: ['openai', 'anthropic'] } });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);
    expect(screen.getByText(t.runtimeSpecFlavorsNotOnApplicationHint)).toBeInTheDocument();
    expect(
      screen.queryByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint),
    ).not.toBeInTheDocument();
  });

  it('warns about text flavors on an explicit sd type, and not on another type', async () => {
    await openFlavorSpecEdit({
      binary: '/opt/sd/sd-server',
      type: 'stable_diffusion_cpp',
      effective_type: 'stable_diffusion_cpp',
      api_flavors: ['openai', 'anthropic'],
    });
    expect(screen.getByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint)).toBeInTheDocument();

    await pickFlavorFormType(t.runtimeSpecTypeLlamaCpp);
    expect(
      screen.queryByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint),
    ).not.toBeInTheDocument();
  });

  it('clears the text-flavor hint once only openai_images is ticked', async () => {
    await openFlavorSpecEdit({
      binary: '/opt/sd/sd-server',
      type: 'stable_diffusion_cpp',
      effective_type: 'stable_diffusion_cpp',
      api_flavors: ['openai', 'openai_images'],
    });
    expect(screen.getByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint)).toBeInTheDocument();

    fireEvent.click(flavorBoxes().openai);
    expect(
      screen.queryByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint),
    ).not.toBeInTheDocument();
  });

  it('warns under Auto for a loaded spec that resolved to sd, until its binary changes', async () => {
    await openFlavorSpecEdit({
      binary: '/opt/sd/sd-server',
      type: '',
      effective_type: 'stable_diffusion_cpp',
      api_flavors: ['openai', 'anthropic'],
    });
    expect(screen.getByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint)).toBeInTheDocument();

    // The resolved type is stale once the binary changes: the detection is
    // Go-only, so the form stops claiming the spec is sd.
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/other-server' },
    });
    expect(
      screen.queryByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint),
    ).not.toBeInTheDocument();

    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    expect(screen.getByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint)).toBeInTheDocument();
  });

  it('stops warning when a loaded explicit sd spec switches to Auto, since only its Type made it sd', async () => {
    // The binary is one the backend's detection does not know, so under Auto
    // the saved spec resolves to custom and draws no sd warning.
    await openFlavorSpecEdit({
      binary: '/usr/local/bin/flux-wrapper.sh',
      type: 'stable_diffusion_cpp',
      effective_type: 'stable_diffusion_cpp',
      api_flavors: ['openai', 'anthropic'],
    });
    expect(screen.getByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint)).toBeInTheDocument();

    await pickFlavorFormType(t.runtimeSpecTypeAuto);
    expect(flavorBoxes().openai).toBeChecked();
    expect(
      screen.queryByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint),
    ).not.toBeInTheDocument();
  });

  it('forgets the loaded spec’s resolved type when a Create opens', async () => {
    await openFlavorSpecEdit(
      {
        binary: '/opt/sd/sd-server',
        type: '',
        effective_type: 'stable_diffusion_cpp',
        api_flavors: ['openai', 'anthropic'],
      },
      { ...application, api_flavors: ['openai', 'anthropic'] },
    );
    expect(screen.getByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    expect(
      screen.queryByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint),
    ).not.toBeInTheDocument();
  });

  it('does not warn under Auto for a loaded spec that resolved to another type', async () => {
    await openFlavorSpecEdit({
      binary: '/usr/bin/llama-server',
      type: '',
      effective_type: 'llama_cpp',
      api_flavors: ['openai', 'anthropic'],
    });
    expect(
      screen.queryByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint),
    ).not.toBeInTheDocument();
  });

  it('does not warn under Auto on Create, whatever the binary', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    expect(
      screen.queryByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint),
    ).not.toBeInTheDocument();
  });
});

// A switch of Type to or from stable_diffusion_cpp moves the API-variant block
// only while it still holds the values the form put there, judged against the
// parent template and the sd default.
describe('RuntimeAdminSection launch-spec type-switch flavor defaults', () => {
  it('sets openai_images with both modes disabled when an untouched Create switches to sd', async () => {
    const { putSpecs } = renderSection({
      application: {
        ...application,
        api_flavors: ['openai', 'anthropic'],
        responses_mode: 'passthrough',
        messages_mode: 'translate',
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);

    expect(flavorBoxes().images).toBeChecked();
    expect(flavorBoxes().openai).not.toBeChecked();
    expect(flavorBoxes().anthropic).not.toBeChecked();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai_images']);
    expect(putSpecs[0].body.responses_mode).toBe('disabled');
    expect(putSpecs[0].body.messages_mode).toBe('disabled');
  });

  it('restores the replaced values, not the template, on a switch back to an explicit type', async () => {
    const { putSpecs } = renderSection({
      application: {
        ...application,
        api_flavors: ['openai', 'anthropic'],
        responses_mode: 'passthrough',
        messages_mode: 'passthrough',
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    // The same flavor set in another order, and a mode off the template: the
    // switch to sd still counts the flavors as untouched.
    fireEvent.click(flavorBoxes().openai);
    fireEvent.click(flavorBoxes().openai);
    await pickFlavorFormMode(t.applicationResponsesMode, t.applicationModeTranslate);

    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);
    expect(flavorBoxes().images).toBeChecked();
    await pickFlavorFormType(t.runtimeSpecTypeLlamaCpp);

    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).toBeChecked();
    expect(flavorBoxes().images).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['anthropic', 'openai']);
    expect(putSpecs[0].body.responses_mode).toBe('translate');
    expect(putSpecs[0].body.messages_mode).toBe('passthrough');
  });

  it('restores the parent template when a spec loaded as sd switches to an explicit type', async () => {
    const { putSpecs } = await openFlavorSpecEdit(
      {
        binary: '/opt/sd/sd-server',
        type: 'stable_diffusion_cpp',
        effective_type: 'stable_diffusion_cpp',
        api_flavors: ['openai_images'],
        responses_mode: 'disabled',
        messages_mode: 'disabled',
      },
      {
        ...application,
        api_flavors: ['openai', 'anthropic', 'openai_images'],
        responses_mode: 'translate',
        messages_mode: 'passthrough',
      },
    );
    await pickFlavorFormType(t.runtimeSpecTypeVllm);

    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).toBeChecked();
    expect(flavorBoxes().images).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic']);
    expect(putSpecs[0].body.responses_mode).toBe('translate');
    expect(putSpecs[0].body.messages_mode).toBe('passthrough');
  });

  it('moves nothing when an sd spec switches to Auto', async () => {
    const { putSpecs } = await openFlavorSpecEdit({
      binary: '/opt/sd/sd-server',
      type: 'stable_diffusion_cpp',
      effective_type: 'stable_diffusion_cpp',
      api_flavors: ['openai_images'],
      responses_mode: 'disabled',
      messages_mode: 'disabled',
    });
    await pickFlavorFormType(t.runtimeSpecTypeAuto);

    expect(flavorBoxes().images).toBeChecked();
    expect(flavorBoxes().openai).not.toBeChecked();
    expect(flavorBoxes().anthropic).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('');
    expect(putSpecs[0].body.api_flavors).toEqual(['openai_images']);
    expect(putSpecs[0].body.responses_mode).toBe('disabled');
    expect(putSpecs[0].body.messages_mode).toBe('disabled');
  });

  it('leaves flavors other than the template alone on a switch to sd', async () => {
    renderSection({ application: { ...application, api_flavors: ['openai', 'anthropic'] } });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.click(flavorBoxes().anthropic);
    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);

    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).not.toBeChecked();
    expect(flavorBoxes().images).not.toBeChecked();
    expect(screen.getByText(t.runtimeSpecTextFlavorsOnStableDiffusionHint)).toBeInTheDocument();
  });

  it('leaves values other than the sd default alone on a switch away from sd', async () => {
    const { putSpecs } = renderSection({
      application: { ...application, api_flavors: ['openai', 'anthropic'] },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);
    fireEvent.click(flavorBoxes().openai);
    await pickFlavorFormType(t.runtimeSpecTypeLlamaCpp);

    expect(flavorBoxes().images).toBeChecked();
    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai_images', 'openai']);
  });

  it('forgets the replaced values when the form is opened again', async () => {
    const { putSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          binary: '/opt/sd/sd-server',
          type: 'stable_diffusion_cpp',
          effective_type: 'stable_diffusion_cpp',
          api_flavors: ['openai_images'],
          responses_mode: 'disabled',
          messages_mode: 'disabled',
        }),
      },
      application: {
        ...application,
        api_flavors: ['openai', 'anthropic'],
        responses_mode: 'passthrough',
        messages_mode: 'passthrough',
      },
    });
    await screen.findByText('gw-model');
    // A Create that replaced values with a mode off the template, then left.
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    await pickFlavorFormMode(t.applicationResponsesMode, t.applicationModeTranslate);
    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    await pickFlavorFormType(t.runtimeSpecTypeVllm);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic']);
    expect(putSpecs[0].body.responses_mode).toBe('passthrough');
  });

  // resetSpecFields's own reset -- the mirror of the test above, which pins
  // hydrateSpecFields's. A switch to sd remembered while editing a STORED
  // spec must not survive Cancel into a Create opened afterward, even though
  // that Create's own switch to sd is a no-op (its flavors no longer match the
  // template) and so never overwrites the remembered slot by itself.
  it('forgets the values an earlier sd switch remembered when a Create opens', async () => {
    const { putSpecs } = await openFlavorSpecEdit(
      {
        binary: '/usr/bin/llama-server',
        type: 'llama_cpp',
        effective_type: 'llama_cpp',
        api_flavors: ['openai', 'anthropic'],
        responses_mode: 'translate',
        messages_mode: 'passthrough',
      },
      {
        ...application,
        api_flavors: ['openai', 'anthropic'],
        responses_mode: 'passthrough',
        messages_mode: 'passthrough',
      },
    );
    // Remembers {apiFlavors: [openai, anthropic], responsesMode: translate,
    // messagesMode: passthrough}: the stored spec's own values, which equal
    // the template's flavors but not its responses mode.
    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);
    expect(flavorBoxes().images).toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));

    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/sd/sd-server' },
    });
    // Both mode dropdowns are gated on their own flavor's checkbox
    // (ApiVariantControls): set them to disabled here, while openai and
    // anthropic are still ticked, since unticking either below disables its
    // dropdown and freezes the stored mode.
    await pickFlavorFormMode(t.applicationResponsesMode, t.applicationModeDisabled);
    await pickFlavorFormMode(t.applicationMessagesMode, t.applicationModeDisabled);

    // Untick a flavor so THIS switch to sd is a no-op -- the flavors no
    // longer match the template -- and so leaves the remembered slot exactly
    // as it was, whichever value that is.
    fireEvent.click(flavorBoxes().anthropic);
    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);
    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().images).not.toBeChecked();

    // Reach the sd default by hand: [openai_images], both modes disabled.
    fireEvent.click(flavorBoxes().openai);
    fireEvent.click(flavorBoxes().images);
    expect(flavorBoxes().images).toBeChecked();

    await pickFlavorFormType(t.runtimeSpecTypeLlamaCpp);
    // A leaked remembered value would restore the Edit's translate/passthrough
    // spec; a Create that forgot it restores the parent template instead.
    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).toBeChecked();
    expect(flavorBoxes().images).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic']);
    expect(putSpecs[0].body.responses_mode).toBe('passthrough');
    expect(putSpecs[0].body.messages_mode).toBe('passthrough');
  });
});

// audio_cpp is the second launch-spec kind whose form defaults the API-variant
// block: speech only, both coding-agent modes disabled. The rule is the sd one
// (only values the form put there move), and audio.cpp answers GET /health, so
// unlike sd its health path default stays /health.
describe('RuntimeAdminSection audio_cpp launch-spec kind', () => {
  async function openCreateWithBinary(
    parent: Partial<PortalApplication> = { api_flavors: ['openai', 'anthropic'] },
    binary = '/opt/audiocpp/audiocpp_server',
  ) {
    const rendered = renderSection({ application: { ...application, ...parent } });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: binary },
    });
    return rendered;
  }

  it('offers audio_cpp in the Type select', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.runtimeSpecType }));
    expect(
      await screen.findByRole('option', { name: t.runtimeSpecTypeAudioCpp }),
    ).toBeInTheDocument();
  });

  it('shows the audio.cpp note as the type select description, and only for audio_cpp', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect(screen.queryByText(t.runtimeSpecTypeAudioCppNote)).not.toBeInTheDocument();

    await pickFlavorFormType(t.runtimeSpecTypeAudioCpp);
    const typeCombo = screen.getByRole('combobox', { name: t.runtimeSpecType });
    expect(typeCombo).toHaveAccessibleDescription(t.runtimeSpecTypeAudioCppNote);

    await pickFlavorFormType(t.runtimeSpecTypeLlamaCpp);
    expect(screen.queryByText(t.runtimeSpecTypeAudioCppNote)).not.toBeInTheDocument();
  });

  it('sets openai_audio with both modes disabled when an untouched Create switches to audio_cpp', async () => {
    const { putSpecs } = await openCreateWithBinary();
    await pickFlavorFormType(t.runtimeSpecTypeAudioCpp);

    expect(flavorBoxes().audio).toBeChecked();
    expect(flavorBoxes().openai).not.toBeChecked();
    expect(flavorBoxes().anthropic).not.toBeChecked();
    expect(flavorBoxes().images).not.toBeChecked();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.type).toBe('audio_cpp');
    expect(putSpecs[0].body.api_flavors).toEqual(['openai_audio']);
    expect(putSpecs[0].body.responses_mode).toBe('disabled');
    expect(putSpecs[0].body.messages_mode).toBe('disabled');
  });

  // audio.cpp answers GET /health (probed), so the sd health path move must not
  // fire for it.
  it('leaves an untouched health path at /health when audio_cpp is selected', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/health',
    );
    await pickFlavorFormType(t.runtimeSpecTypeAudioCpp);
    const field = screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement;
    expect(field.value).toBe('/health');
    expect(field).toHaveAttribute('placeholder', '/health');
  });

  // The sd default moved the untouched path to /v1/models; audio.cpp answers
  // /v1/models too but its health endpoint is /health, so leaving sd for it
  // must move the path back, and an edited path must stay put.
  it('moves an untouched health path from the sd default back to /health on a switch to audio_cpp', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    const field = () => screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement;

    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);
    expect(field().value).toBe('/v1/models');
    await pickFlavorFormType(t.runtimeSpecTypeAudioCpp);
    expect(field().value).toBe('/health');
    expect(field()).toHaveAttribute('placeholder', '/health');
  });

  it('keeps an edited health path on a switch from the sd default to audio_cpp', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);
    fireEvent.change(screen.getByLabelText(t.runtimeSpecHealthPath), {
      target: { value: '/ready' },
    });
    await pickFlavorFormType(t.runtimeSpecTypeAudioCpp);
    expect((screen.getByLabelText(t.runtimeSpecHealthPath) as HTMLInputElement).value).toBe(
      '/ready',
    );
  });

  it('restores the replaced values, not the template, on a switch back to an explicit type', async () => {
    const { putSpecs } = await openCreateWithBinary();
    fireEvent.click(flavorBoxes().openai);
    fireEvent.click(flavorBoxes().openai);
    await pickFlavorFormMode(t.applicationResponsesMode, t.applicationModeTranslate);

    await pickFlavorFormType(t.runtimeSpecTypeAudioCpp);
    expect(flavorBoxes().audio).toBeChecked();
    await pickFlavorFormType(t.runtimeSpecTypeLlamaCpp);

    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).toBeChecked();
    expect(flavorBoxes().audio).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['anthropic', 'openai']);
    expect(putSpecs[0].body.responses_mode).toBe('translate');
  });

  it('keeps the original values across a hop from the sd default to the audio default and back out', async () => {
    const { putSpecs } = await openCreateWithBinary();
    await pickFlavorFormMode(t.applicationResponsesMode, t.applicationModeTranslate);

    await pickFlavorFormType(t.runtimeSpecTypeStableDiffusionCpp);
    expect(flavorBoxes().images).toBeChecked();
    await pickFlavorFormType(t.runtimeSpecTypeAudioCpp);
    expect(flavorBoxes().audio).toBeChecked();
    expect(flavorBoxes().images).not.toBeChecked();
    await pickFlavorFormType(t.runtimeSpecTypeLlamaCpp);

    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).toBeChecked();
    expect(flavorBoxes().audio).not.toBeChecked();
    expect(flavorBoxes().images).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic']);
    expect(putSpecs[0].body.responses_mode).toBe('translate');
  });

  it('restores the parent template when a spec loaded as audio_cpp switches to an explicit type', async () => {
    const { putSpecs } = await openFlavorSpecEdit(
      {
        binary: '/opt/audiocpp/audiocpp_server',
        type: 'audio_cpp',
        effective_type: 'audio_cpp',
        api_flavors: ['openai_audio'],
        responses_mode: 'disabled',
        messages_mode: 'disabled',
      },
      {
        ...application,
        api_flavors: ['openai', 'anthropic', 'openai_audio'],
        responses_mode: 'translate',
        messages_mode: 'passthrough',
      },
    );
    await pickFlavorFormType(t.runtimeSpecTypeVllm);

    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).toBeChecked();
    expect(flavorBoxes().audio).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic']);
    expect(putSpecs[0].body.responses_mode).toBe('translate');
  });

  it('leaves flavors other than the template alone on a switch to audio_cpp', async () => {
    await openCreateWithBinary();
    fireEvent.click(flavorBoxes().anthropic);
    await pickFlavorFormType(t.runtimeSpecTypeAudioCpp);

    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).not.toBeChecked();
    expect(flavorBoxes().audio).not.toBeChecked();
  });

  // The spec's own flavor authority must be able to carry openai_audio: the
  // speech relay refuses an agent-launched child whose spec does not declare it.
  it('sends openai_audio in the spec PUT body once its checkbox is ticked', async () => {
    const { putSpecs } = await openCreateWithBinary();
    const audio = flavorBoxes().audio;
    // Opt-in: the parent application does not declare it, so it starts unticked.
    expect(audio).not.toBeChecked();
    fireEvent.click(audio);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic', 'openai_audio']);
  });

  it('does not carry the parent application openai_audio into a new spec', async () => {
    const { putSpecs } = await openCreateWithBinary(
      { api_flavors: ['openai', 'anthropic', 'openai_audio'] },
      '/usr/bin/llama-server',
    );
    expect(flavorBoxes().audio).not.toBeChecked();
    expect(flavorBoxes().openai).toBeChecked();
    expect(flavorBoxes().anthropic).toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai', 'anthropic']);
  });

  // Under a parent whose flavors are EXACTLY [openai_audio], dropping the
  // opt-in flavor would open the spec with nothing ticked, a state the form
  // refuses to save: inherit it as-is, as for an images-only parent.
  it('inherits openai_audio into a new spec when the parent application is audio-only', async () => {
    const { putSpecs } = await openCreateWithBinary({ api_flavors: ['openai_audio'] });
    expect(flavorBoxes().audio).toBeChecked();
    expect(flavorBoxes().openai).not.toBeChecked();
    expect(flavorBoxes().anthropic).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai_audio']);
  });

  it('warns when the switch to audio_cpp ticks openai_audio under a parent without it', async () => {
    await openCreateWithBinary({ api_flavors: ['openai', 'anthropic'] });
    expect(screen.queryByText(t.runtimeSpecFlavorsNotOnApplicationHint)).not.toBeInTheDocument();
    await pickFlavorFormType(t.runtimeSpecTypeAudioCpp);
    expect(screen.getByText(t.runtimeSpecFlavorsNotOnApplicationHint)).toBeInTheDocument();
  });

  it('shows a stored spec openai_audio as ticked, and unticking it removes it from the PUT', async () => {
    const { putSpecs } = await openFlavorSpecEdit(
      {
        binary: '/opt/audiocpp/audiocpp_server',
        type: 'audio_cpp',
        effective_type: 'audio_cpp',
        api_flavors: ['openai', 'openai_audio'],
      },
      { ...application, api_flavors: ['openai', 'anthropic', 'openai_audio'] },
    );
    expect(flavorBoxes().audio).toBeChecked();
    fireEvent.click(flavorBoxes().audio);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.api_flavors).toEqual(['openai']);
  });
});

// ---------------------------------------------------------------------------
// #430: a spec's log files. A repeatable {name, path} list; like config_files
// it rides a FULL-document PUT, so the load -> save round trip matters most.
// ---------------------------------------------------------------------------
describe('RuntimeAdminSection log files editor (#430)', () => {
  const filesOnTheServer = [
    { name: 'engine', path: '${CONFIG_DIR}/engine.log' },
    { name: 'Access', path: '/var/log/access.log' },
  ];

  async function openEditFor(spec: Partial<RuntimeSpec>, extra: { report?: RuntimeReport } = {}) {
    const rendered = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          id: 'spec_1',
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          ...spec,
        }),
      },
      ...extra,
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    return rendered;
  }

  async function settleReport() {
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
  }

  function nameFields() {
    return screen.queryAllByLabelText(t.runtimeSpecLogFileName) as HTMLInputElement[];
  }
  function pathFields() {
    return screen.queryAllByLabelText(t.runtimeSpecLogFilePath) as HTMLInputElement[];
  }
  const addButton = () => screen.getByRole('button', { name: t.runtimeSpecLogFileAdd });

  it('starts with no rows and adds an empty name + path pair per click', async () => {
    await openEditFor({ log_files: [] });
    expect(nameFields()).toHaveLength(0);
    fireEvent.click(addButton());
    expect(nameFields()).toHaveLength(1);
    expect(pathFields()[0]).toHaveValue('');
  });

  it('round-trips loaded log files into the PUT body, edits included, without a row key', async () => {
    const { putSpecs } = await openEditFor({ log_files: filesOnTheServer });
    expect(nameFields().map((f) => f.value)).toEqual(['engine', 'Access']);
    expect(pathFields().map((f) => f.value)).toEqual([
      '${CONFIG_DIR}/engine.log',
      '/var/log/access.log',
    ]);

    // An unrelated save carries the list verbatim.
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.log_files).toEqual(filesOnTheServer);
  });

  it('sends the edited list', async () => {
    const { putSpecs } = await openEditFor({ log_files: filesOnTheServer });
    fireEvent.change(pathFields()[1], { target: { value: '/var/log/other.log' } });
    fireEvent.click(screen.getAllByRole('button', { name: t.runtimeSpecLogFileRemove })[0]);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.log_files).toEqual([{ name: 'Access', path: '/var/log/other.log' }]);
  });

  it('sends an explicit empty list when the spec has none', async () => {
    const { putSpecs } = await openEditFor({});
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.log_files).toEqual([]);
  });

  it('stops offering Add at the limit of 4 files', async () => {
    await openEditFor({
      log_files: [1, 2, 3].map((i) => ({ name: `l${i}`, path: `/var/log/l${i}.log` })),
    });
    expect(addButton()).toBeEnabled();
    fireEvent.click(addButton());
    expect(nameFields()).toHaveLength(4);
    expect(addButton()).toBeDisabled();
    fireEvent.click(screen.getAllByRole('button', { name: t.runtimeSpecLogFileRemove })[0]);
    expect(addButton()).toBeEnabled();
  });

  it('shows an inline error for the reserved name "process" and refuses the save', async () => {
    const { putSpecs } = await openEditFor({ log_files: [] });
    fireEvent.click(addButton());
    fireEvent.change(nameFields()[0], { target: { value: 'Process' } });
    fireEvent.change(pathFields()[0], { target: { value: '/var/log/x.log' } });
    expect(await screen.findByText(t.runtimeSpecLogFileNameReserved)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(
      await screen.findByText(
        `${t.runtimeSpecLogFiles} (Process): ${t.runtimeSpecLogFileNameReserved}`,
      ),
    ).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });

  it('shows an inline error for a relative path', async () => {
    await openEditFor({ log_files: [] });
    fireEvent.click(addButton());
    fireEvent.change(nameFields()[0], { target: { value: 'x' } });
    fireEvent.change(pathFields()[0], { target: { value: 'relative/x.log' } });
    expect(await screen.findByText(t.runtimeSpecLogFilePathNotAbsolute)).toBeInTheDocument();
  });

  it("refuses a log file at the path of one of the spec's config files", async () => {
    const { putSpecs } = await openEditFor({
      config_files: [{ name: 'run.json', content: '{}' }],
      log_files: [{ name: 'x', path: '${CONFIG_DIR}/RUN.json' }],
    });
    expect(await screen.findByText(t.runtimeSpecLogFilePathIsConfigFile)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(
      await screen.findByText(
        `${t.runtimeSpecLogFiles} (x): ${t.runtimeSpecLogFilePathIsConfigFile}`,
      ),
    ).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });

  describe('agent feature warning (runtime_log_files)', () => {
    const withFiles = { log_files: [filesOnTheServer[0]] };

    it('warns, naming the agent version, when the agent does not declare runtime_log_files', async () => {
      await openEditFor(withFiles, {
        report: makeReport({ agent_version: '0.25.2', agent_features: ['runtime_manager'] }),
      });
      const warning = await screen.findByText(t.runtimeSpecAgentNoLogFiles, { exact: false });
      expect(warning).toHaveTextContent('0.25.2');
    });

    it('stays quiet when the agent declares runtime_log_files', async () => {
      await openEditFor(withFiles, {
        report: makeReport({
          agent_version: '0.26.0',
          agent_features: ['runtime_manager', 'runtime_log_files'],
        }),
      });
      await settleReport();
      expect(
        screen.queryByText(t.runtimeSpecAgentNoLogFiles, { exact: false }),
      ).not.toBeInTheDocument();
    });

    it('stays quiet for a spec without log files', async () => {
      await openEditFor(
        { log_files: [] },
        { report: makeReport({ agent_version: '0.25.2', agent_features: ['runtime_manager'] }) },
      );
      await settleReport();
      expect(
        screen.queryByText(t.runtimeSpecAgentNoLogFiles, { exact: false }),
      ).not.toBeInTheDocument();
    });

    it('is advisory: saving still works', async () => {
      const { putSpecs } = await openEditFor(withFiles, {
        report: makeReport({ agent_version: '0.25.2', agent_features: ['runtime_manager'] }),
      });
      await screen.findByText(t.runtimeSpecAgentNoLogFiles, { exact: false });
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.log_files).toEqual(withFiles.log_files);
    });
  });
});

// ---------------------------------------------------------------------------
// #257: a spec's config files. The editor is a repeatable {name, content}
// list; the form's PUT is a FULL document, so the load -> save round trip of
// files set through the API (which this form may never have touched) is the
// property that matters most here.
// ---------------------------------------------------------------------------
describe('RuntimeAdminSection config files editor (#257)', () => {
  const filesOnTheServer = [
    { name: 'models.ini', content: '[a]\nmodel = /models/a.gguf\nport = ${PORT}\n' },
    { name: 'Chat.Template.jinja', content: '{{ messages }}\n' },
  ];

  async function openEditFor(spec: Partial<RuntimeSpec>, extra: { report?: RuntimeReport } = {}) {
    const rendered = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          id: 'spec_1',
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          ...spec,
        }),
      },
      ...extra,
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    return rendered;
  }

  async function openCreateAndFillBase() {
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
  }

  // The agent-feature warning is gated on the report GET having settled, so a
  // "stays quiet" assertion made before that is vacuous. A macrotask turn runs
  // after every pending microtask, which is what the fake report resolves on.
  async function settleReport() {
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
  }

  function nameFields() {
    return screen.queryAllByLabelText(t.runtimeSpecConfigFileName) as HTMLInputElement[];
  }
  function contentFields() {
    return screen.queryAllByLabelText(t.runtimeSpecConfigFileContent) as HTMLTextAreaElement[];
  }
  function addFile(name: string, content: string) {
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecConfigFileAdd }));
    const names = nameFields();
    const contents = contentFields();
    fireEvent.change(names[names.length - 1], { target: { value: name } });
    fireEvent.change(contents[contents.length - 1], { target: { value: content } });
  }

  it('starts with no rows and adds an empty name + content pair per click', async () => {
    renderSection();
    await openCreateAndFillBase();
    expect(screen.getByText(t.runtimeSpecConfigFiles)).toBeInTheDocument();
    expect(nameFields()).toHaveLength(0);

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecConfigFileAdd }));
    expect(nameFields()).toHaveLength(1);
    expect(contentFields()).toHaveLength(1);
    expect(nameFields()[0]).toHaveValue('');
    expect(contentFields()[0]).toHaveValue('');

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecConfigFileAdd }));
    expect(nameFields()).toHaveLength(2);
  });

  it('binds name and (multi-line) content per row', async () => {
    renderSection();
    await openCreateAndFillBase();
    addFile('a.ini', 'line one\nline two');
    addFile('b.ini', 'other');

    expect(nameFields().map((f) => f.value)).toEqual(['a.ini', 'b.ini']);
    expect(contentFields().map((f) => f.value)).toEqual(['line one\nline two', 'other']);
    // Multi-line, not a single-line input.
    expect(contentFields()[0].tagName).toBe('TEXTAREA');
  });

  it('removes exactly the clicked row and keeps the others in order', async () => {
    renderSection();
    await openCreateAndFillBase();
    addFile('first.ini', '1');
    addFile('second.ini', '2');
    addFile('third.ini', '3');

    fireEvent.click(screen.getAllByRole('button', { name: t.runtimeSpecConfigFileRemove })[1]);

    expect(nameFields().map((f) => f.value)).toEqual(['first.ini', 'third.ini']);
    expect(contentFields().map((f) => f.value)).toEqual(['1', '3']);
  });

  it('stops offering Add at the gateway limit of 16 files', async () => {
    // Seeded through a loaded spec: sixteen click-by-click renders of this
    // whole form (each row is two MUI text fields) outrun the test timeout.
    await openEditFor({
      config_files: Array.from({ length: 15 }, (_, i) => ({ name: `f${i}.ini`, content: '' })),
    });
    expect(nameFields()).toHaveLength(15);
    expect(screen.getByRole('button', { name: t.runtimeSpecConfigFileAdd })).toBeEnabled();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecConfigFileAdd }));
    expect(nameFields()).toHaveLength(16);
    expect(screen.getByRole('button', { name: t.runtimeSpecConfigFileAdd })).toBeDisabled();

    fireEvent.click(screen.getAllByRole('button', { name: t.runtimeSpecConfigFileRemove })[0]);
    expect(nameFields()).toHaveLength(15);
    expect(screen.getByRole('button', { name: t.runtimeSpecConfigFileAdd })).toBeEnabled();
  });

  describe('buildSpecBody', () => {
    it('sends config_files as plain {name, content} pairs in row order', async () => {
      const { putSpecs } = renderSection();
      await openCreateAndFillBase();
      addFile('b.ini', 'second alphabetically, first typed');
      addFile('a.ini', 'x');
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

      await waitFor(() => expect(putSpecs).toHaveLength(1));
      // toEqual on the whole array: any form-only field (the row key) leaking
      // onto the wire fails here.
      expect(putSpecs[0].body.config_files).toEqual([
        { name: 'b.ini', content: 'second alphabetically, first typed' },
        { name: 'a.ini', content: 'x' },
      ]);
    });

    it('sends an explicit empty list on an untouched create', async () => {
      const { putSpecs } = renderSection();
      await openCreateAndFillBase();
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.config_files).toEqual([]);
    });
  });

  // THE CARRIED-OVER HAZARD (Task 1): PUT is a full document, and absent
  // `config_files` means "none" to the backend. A form that did not bind the
  // loaded files would silently clear every file set through the API the
  // first time anyone saved an unrelated field.
  describe('round trip of a loaded spec (full-document PUT)', () => {
    it('shows the stored files as rows when the edit form opens', async () => {
      await openEditFor({ config_files: filesOnTheServer });
      expect(nameFields().map((f) => f.value)).toEqual(['models.ini', 'Chat.Template.jinja']);
      expect(contentFields().map((f) => f.value)).toEqual(filesOnTheServer.map((f) => f.content));
    });

    it('an UNTOUCHED load -> save preserves the stored config files byte for byte', async () => {
      const { putSpecs } = await openEditFor({ config_files: filesOnTheServer });
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.config_files).toEqual(filesOnTheServer);
    });

    it('preserves them across an edit of an UNRELATED field', async () => {
      const { putSpecs, storedSpecs } = await openEditFor({ config_files: filesOnTheServer });
      fireEvent.change(screen.getByLabelText(t.runtimeSpecWorkDir), {
        target: { value: '/srv/work' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.work_dir).toBe('/srv/work');
      expect(putSpecs[0].body.config_files).toEqual(filesOnTheServer);
      expect(storedSpecs.map_1.config_files).toEqual(filesOnTheServer);
    });

    it('does not carry one spec files into the next form that opens', async () => {
      // The state is per form session: opening a spec with no files after one
      // with files must not resurrect the first one's rows.
      const { putSpecs } = renderSection({
        mappings: [
          makeMapping({ id: 'map_1', gateway_model_name: 'gw-1' }),
          makeMapping({ id: 'map_2', gateway_model_name: 'gw-2', app_model_name: 'app-2' }),
        ],
        specsByMappingId: {
          map_1: makeSpec({
            configured: true,
            id: 'spec_1',
            mapping_id: 'map_1',
            binary: '/usr/bin/a',
            config_files: filesOnTheServer,
          }),
          map_2: makeSpec({
            configured: true,
            id: 'spec_2',
            mapping_id: 'map_2',
            binary: '/usr/bin/b',
            config_files: [],
          }),
        },
      });
      await screen.findByText('gw-1');
      const editButtons = await screen.findAllByRole('button', { name: t.runtimeSpecEditAction });
      fireEvent.click(editButtons[0]);
      await waitFor(() => expect(nameFields()).toHaveLength(2));
      fireEvent.click(screen.getByRole('button', { name: t.cancel }));

      const again = await screen.findAllByRole('button', { name: t.runtimeSpecEditAction });
      fireEvent.click(again[1]);
      await waitFor(() =>
        expect(screen.getByLabelText(t.runtimeSpecBinary)).toHaveValue('/usr/bin/b'),
      );
      expect(nameFields()).toHaveLength(0);
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.config_files).toEqual([]);
    });

    it('a Create opened after an Edit starts with no rows', async () => {
      renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: {
          map_1: makeSpec({
            configured: true,
            id: 'spec_1',
            mapping_id: 'map_1',
            binary: '/usr/bin/a',
            config_files: filesOnTheServer,
          }),
        },
      });
      await screen.findByText('gw-model');
      fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
      await waitFor(() => expect(nameFields()).toHaveLength(2));
      fireEvent.click(screen.getByRole('button', { name: t.cancel }));

      fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
      await screen.findByLabelText(t.runtimeSpecBinary);
      expect(nameFields()).toHaveLength(0);
    });

    it('a spec loaded without the field (older document) saves as an empty list', async () => {
      const { putSpecs } = await openEditFor({ config_files: undefined });
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.config_files).toEqual([]);
    });

    it('sends the edited list after a row is removed and another changed', async () => {
      const { putSpecs } = await openEditFor({ config_files: filesOnTheServer });
      fireEvent.click(screen.getAllByRole('button', { name: t.runtimeSpecConfigFileRemove })[1]);
      fireEvent.change(contentFields()[0], { target: { value: 'port = 9000\n' } });
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.config_files).toEqual([
        { name: 'models.ini', content: 'port = 9000\n' },
      ]);
    });

    it('removing the last row saves an empty list, which clears the stored files', async () => {
      const { putSpecs } = await openEditFor({ config_files: [filesOnTheServer[0]] });
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecConfigFileRemove }));
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.config_files).toEqual([]);
    });

    it('an admin override PUT replays the loaded files too', async () => {
      const spec = fullSpec({ config_files: filesOnTheServer });
      const { putSpecs, stream } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: spec },
        statusRows: [makeStatus({ spec_id: 'spec_1' })],
      });
      stream.setStatus('open');
      await openStatusTab();

      fireEvent.click(await screen.findByRole('button', { name: t.runtimePinRunning }));

      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.config_files).toEqual(filesOnTheServer);
      expect(putSpecs[0].body).toEqual(expectedBody(spec, 'force_running'));
    });
  });

  describe('client-side validation (mirrors the gateway, before any write)', () => {
    async function expectRefused(message: string) {
      expect(await screen.findAllByText(message, { exact: false })).not.toHaveLength(0);
    }

    it('refuses a path in a name, and creates no mapping', async () => {
      const { created, putSpecs } = renderSection();
      await openCreateAndFillBase();
      addFile('../etc/passwd', 'x');
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

      await expectRefused(t.runtimeSpecConfigFileNameInvalid);
      // The mapping is written BEFORE its spec: a refusal must come first, or a
      // bad name leaves a spec-less mapping behind.
      expect(created).toHaveLength(0);
      expect(putSpecs).toHaveLength(0);
    });

    it('refuses a blank name', async () => {
      const { created } = renderSection();
      await openCreateAndFillBase();
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecConfigFileAdd }));
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

      await expectRefused(t.runtimeSpecConfigFileNameBlank);
      expect(created).toHaveLength(0);
    });

    it('refuses a repeated name, case-insensitively', async () => {
      const { created } = renderSection();
      await openCreateAndFillBase();
      addFile('Models.ini', '1');
      addFile('models.INI', '2');
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

      await expectRefused(t.runtimeSpecConfigFileNameDuplicate);
      expect(created).toHaveLength(0);
    });

    it.each(['token=${API_TOKEN}', 'key=${AGENT_ENV:HF_TOKEN}'])(
      'refuses the secret placeholder in %j',
      async (content) => {
        const { created, putSpecs } = renderSection();
        await openCreateAndFillBase();
        addFile('secrets.ini', content);
        fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

        await expectRefused(t.runtimeSpecConfigFileSecretPlaceholder);
        expect(created).toHaveLength(0);
        expect(putSpecs).toHaveLength(0);
      },
    );

    it('refuses on an EDIT too, before the mapping PATCH', async () => {
      const { fakeApi, putSpecs } = await openEditFor({ config_files: filesOnTheServer });
      fireEvent.change(nameFields()[0], { target: { value: 'a/b' } });
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await expectRefused(t.runtimeSpecConfigFileNameInvalid);
      expect(fakeApi.updateMapping).not.toHaveBeenCalled();
      expect(putSpecs).toHaveLength(0);
    });

    it('marks the offending name field as invalid while typing', async () => {
      renderSection();
      await openCreateAndFillBase();
      addFile('ok.ini', '');
      addFile('bad/name', '');
      expect(nameFields()[0]).toHaveAttribute('aria-invalid', 'false');
      expect(nameFields()[1]).toHaveAttribute('aria-invalid', 'true');
      expect(screen.getByText(t.runtimeSpecConfigFileNameInvalid)).toBeInTheDocument();
    });

    it('a clean list is not refused', async () => {
      const { putSpecs } = renderSection();
      await openCreateAndFillBase();
      addFile('models.ini', 'port = ${PORT}\ndir = ${CONFIG_DIR}\nmodel = ${MODEL}\n');
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

      await waitFor(() => expect(putSpecs).toHaveLength(1));
    });
  });

  describe('agent feature warning (runtime_config_files)', () => {
    const withFiles = { config_files: [filesOnTheServer[0]] };

    it('warns, naming the agent version, when the agent does not declare runtime_config_files', async () => {
      await openEditFor(withFiles, {
        report: makeReport({ agent_version: '0.9.2', agent_features: ['runtime_manager'] }),
      });
      const warning = await screen.findByText(t.runtimeSpecAgentNoConfigFiles, { exact: false });
      expect(warning).toHaveTextContent('0.9.2');
    });

    it('stays quiet when the agent declares runtime_config_files', async () => {
      await openEditFor(withFiles, {
        report: makeReport({
          agent_version: '0.10.0',
          agent_features: ['runtime_manager', 'runtime_config_files'],
        }),
      });
      await screen.findByLabelText(t.runtimeSpecConfigFileName);
      await settleReport();
      expect(
        screen.queryByText(t.runtimeSpecAgentNoConfigFiles, { exact: false }),
      ).not.toBeInTheDocument();
    });

    it('stays quiet for a spec without config files, even on an old agent', async () => {
      await openEditFor(
        { config_files: [] },
        { report: makeReport({ agent_version: '0.9.2', agent_features: ['runtime_manager'] }) },
      );
      await settleReport();
      expect(
        screen.queryByText(t.runtimeSpecAgentNoConfigFiles, { exact: false }),
      ).not.toBeInTheDocument();
    });

    it('appears as soon as a file row is added on an old agent', async () => {
      renderSection({
        report: makeReport({ agent_version: '0.9.2', agent_features: ['runtime_manager'] }),
      });
      await openCreateAndFillBase();
      await settleReport();
      expect(
        screen.queryByText(t.runtimeSpecAgentNoConfigFiles, { exact: false }),
      ).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecConfigFileAdd }));
      expect(
        await screen.findByText(t.runtimeSpecAgentNoConfigFiles, { exact: false }),
      ).toBeInTheDocument();
    });

    it('is advisory: it never blocks the save', async () => {
      const { putSpecs } = await openEditFor(withFiles, {
        report: makeReport({ agent_version: '0.9.2', agent_features: [] }),
      });
      await screen.findByText(t.runtimeSpecAgentNoConfigFiles, { exact: false });
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.config_files).toEqual(withFiles.config_files);
    });
  });
});

// The spec's host-RAM estimate: ONE spec-level field (RAM is host-scoped, so it
// is not a per-GPU row field). The form's PUT is a full-document upsert in
// which an absent estimate is applied as 0 and clears a stored one, so what
// this block pins above all is the ROUND TRIP: a save that never touched the
// field must still carry the stored value.
describe('RuntimeAdminSection spec-level RAM estimate', () => {
  function ramField(): HTMLInputElement {
    return screen.getByLabelText(t.runtimeSpecRamEstimate) as HTMLInputElement;
  }

  it('round-trips the estimate: shows the stored value and PUTs the edited one', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({ ram_estimate_mb: 4096 });

    expect(ramField().value).toBe('4096');
    expect(ramField()).toHaveAttribute('type', 'number');
    expect(ramField()).toHaveAttribute('min', '0');

    fireEvent.change(ramField(), { target: { value: '8192' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.ram_estimate_mb).toBe(8192);
  });

  it('a save that never touched the field restates the stored estimate', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({ ram_estimate_mb: 4096 });

    // An unrelated edit, then save: the estimate must ride along or this save
    // would clear one an operator set through the API.
    fireEvent.change(screen.getByLabelText(t.runtimeSpecWorkDir), {
      target: { value: '/opt/elsewhere' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.ram_estimate_mb).toBe(4096);
  });

  it('shows the agent-owned measurement read-only and never sends it', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({
      ram_estimate_mb: 4096,
      ram_measured_mb: 6000,
    });
    // The last measured RAM is shown under the estimate field (the host-scoped
    // analogue of each GPU row's measured VRAM), so the override is set against
    // a visible number -- but it is agent-owned and must never ride the PUT.
    expect(screen.getByText(`${t.runtimeSpecRamMeasured}: 6000 MB`)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect('ram_measured_mb' in putSpecs[0].body).toBe(false);
  });

  it('is a single spec-level field, however many GPU rows the spec has', async () => {
    await openApiTokenSpecEdit({
      ram_estimate_mb: 2048,
      gpus: [
        { vendor: '', index: 0, vram_estimate_mb: 8000, vram_measured_mb: 0 },
        { vendor: '', index: 1, vram_estimate_mb: 3000, vram_measured_mb: 0 },
      ],
    });

    expect(screen.getAllByLabelText(t.runtimeSpecVram)).toHaveLength(2);
    expect(screen.getAllByLabelText(t.runtimeSpecRamEstimate)).toHaveLength(1);
    expect(screen.getByText(t.runtimeSpecRamEstimateHint)).toBeInTheDocument();
  });

  it('a cleared field saves as 0 (no estimate), like every other numeric field', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({ ram_estimate_mb: 4096 });

    fireEvent.change(ramField(), { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.ram_estimate_mb).toBe(0);
  });

  it('starts a new spec at 0 and PUTs what was typed', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect(ramField().value).toBe('0');

    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    fireEvent.change(ramField(), { target: { value: '12288' } });
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.ram_estimate_mb).toBe(12288);
  });
});

// Instance settings (#340). A spec opts into several instances (processes) with
// "Multiple instances"; the bounds and the per-instance parallelism mean
// nothing without it, so they are shown only with it ticked -- and sent on
// every save regardless, because the PUT is a full document.
describe('RuntimeAdminSection instance settings', () => {
  async function openFilledCreate() {
    const handles = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/audio-server' },
    });
    return handles;
  }

  function tickReplicable() {
    fireEvent.click(screen.getByLabelText(t.runtimeSpecReplicable));
  }

  // The words runtimeSpecAutoIdleTimeout puts after the measured startup to
  // name the idle timeout in effect, whatever its figure: what two lines with
  // different figures share past the startup both begin with. Read off the
  // i18n object, so an assertion on them holds in every language.
  function idleTimeoutInEffectWords(): string {
    const one = t.runtimeSpecAutoIdleTimeout(1, 0);
    const two = t.runtimeSpecAutoIdleTimeout(2, 0);
    let shared = 0;
    while (shared < one.length && one[shared] === two[shared]) shared++;
    return one.slice(t.runtimeSpecMeasuredStartup(0).length, shared);
  }

  it('reveals min, max and the parallel requests per instance only with "Multiple instances" ticked', async () => {
    await openFilledCreate();
    expect(screen.queryByLabelText(t.runtimeSpecMinInstances)).not.toBeInTheDocument();
    expect(screen.queryByLabelText(t.runtimeSpecMaxInstances)).not.toBeInTheDocument();
    expect(screen.queryByLabelText(t.runtimeSpecInstanceParallelism)).not.toBeInTheDocument();

    tickReplicable();

    expect(screen.getByLabelText(t.runtimeSpecMinInstances)).toHaveValue(null);
    expect(screen.getByLabelText(t.runtimeSpecMaxInstances)).toHaveValue(null);
    // Both counts carry the agent's cap of 64 instances as the field's bound.
    expect(screen.getByLabelText(t.runtimeSpecMinInstances)).toHaveAttribute('max', '64');
    expect(screen.getByLabelText(t.runtimeSpecMaxInstances)).toHaveAttribute('max', '64');
    // An empty maximum is "unlimited", and the field says so.
    expect(screen.getByText(t.runtimeSpecMaxInstancesUnlimited)).toBeInTheDocument();
    expect(screen.getByLabelText(t.runtimeSpecInstanceParallelism)).toHaveValue(1);
    // Pinned stays beside it: it is what keeps instance 0 up.
    expect(screen.getByLabelText(t.runtimeSpecPinned)).toBeInTheDocument();

    tickReplicable();
    expect(screen.queryByLabelText(t.runtimeSpecMinInstances)).not.toBeInTheDocument();
  });

  it('sends an empty min and max as 0 -- none and unlimited -- and the parallelism as 1', async () => {
    const { putSpecs } = await openFilledCreate();
    tickReplicable();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    const body = putSpecs[0].body;
    expect(body.replicable).toBe(true);
    expect(body.min_instances).toBe(0);
    expect(body.max_instances).toBe(0);
    expect(body.instance_parallelism).toBe(1);
  });

  it('sends the typed bounds and parallelism', async () => {
    const { putSpecs } = await openFilledCreate();
    tickReplicable();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecMinInstances), { target: { value: '1' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecMaxInstances), { target: { value: '3' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecInstanceParallelism), {
      target: { value: '2' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toMatchObject({
      replicable: true,
      min_instances: 1,
      max_instances: 3,
      instance_parallelism: 2,
    });
  });

  // Unticked, the three settings are not on screen and mean nothing: the form
  // sends the backend's neutral values, never what the hidden fields hold.
  it('saves a spec that does not opt in as one instance with no bounds', async () => {
    const { putSpecs } = await openFilledCreate();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toMatchObject({
      replicable: false,
      min_instances: 0,
      max_instances: 0,
      instance_parallelism: 0,
    });
  });

  // The test awaits nothing but the PUT, and the checkbox is looked up once:
  // every label query on the create form is costly (see the file's timeout).
  it('sends the neutral 0/0/0 once unticked, and never refuses what the hidden fields hold', async () => {
    const { created, putSpecs } = await openFilledCreate();
    const replicableBox = screen.getByLabelText(t.runtimeSpecReplicable);
    fireEvent.click(replicableBox);
    fireEvent.change(screen.getByLabelText(t.runtimeSpecMinInstances), { target: { value: '3' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecMaxInstances), { target: { value: '2' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecInstanceParallelism), {
      target: { value: '4' },
    });
    fireEvent.click(replicableBox);

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(created).toHaveLength(1);
    expect(screen.queryByText(t.errorRuntimeSpecInstancesInvalid)).not.toBeInTheDocument();
    expect(putSpecs[0].body).toMatchObject({
      replicable: false,
      min_instances: 0,
      max_instances: 0,
      instance_parallelism: 0,
    });
  });

  it('saves a stored replicable spec unticked as the neutral 0/0/0', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({
      replicable: true,
      min_instances: 2,
      max_instances: 5,
      instance_parallelism: 4,
    });
    fireEvent.click(screen.getByLabelText(t.runtimeSpecReplicable));

    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toMatchObject({
      replicable: false,
      min_instances: 0,
      max_instances: 0,
      instance_parallelism: 0,
    });
  });

  // Ticked, every setting is checked before the round trip. The fields' own
  // min/max/step attributes stop most of these in a browser already, so the
  // form is submitted directly here: the submit event reaches the handler
  // without the browser's constraint validation, which is what proves the
  // handler's own check (and what a browser that skips it relies on).
  const invalidTicked = [
    ['a negative minimum', { min: '-1' }],
    ['a negative maximum', { max: '-2' }],
    ['a fractional minimum', { min: '1.5' }],
    ['a fractional maximum', { max: '2.5' }],
    ['a minimum above 64', { min: '65' }],
    ['a maximum above 64', { max: '65' }],
    ['a minimum above the maximum', { min: '3', max: '2' }],
    ['a parallelism of 0', { parallelism: '0' }],
    ['a negative parallelism', { parallelism: '-1' }],
    ['a fractional parallelism', { parallelism: '1.5' }],
  ] as const;

  function typeInstanceSettings(values: { min?: string; max?: string; parallelism?: string }) {
    if (values.min !== undefined)
      fireEvent.change(screen.getByLabelText(t.runtimeSpecMinInstances), {
        target: { value: values.min },
      });
    if (values.max !== undefined)
      fireEvent.change(screen.getByLabelText(t.runtimeSpecMaxInstances), {
        target: { value: values.max },
      });
    if (values.parallelism !== undefined)
      fireEvent.change(screen.getByLabelText(t.runtimeSpecInstanceParallelism), {
        target: { value: values.parallelism },
      });
  }

  function submitSpecForm() {
    fireEvent.submit(screen.getByLabelText(t.runtimeSpecBinary).closest('form')!);
  }

  it.each(invalidTicked)('refuses %s on Create before ever calling the API', async (_, values) => {
    const { created, putSpecs } = await openFilledCreate();
    tickReplicable();
    typeInstanceSettings(values);

    submitSpecForm();

    expect(await screen.findByText(t.errorRuntimeSpecInstancesInvalid)).toBeInTheDocument();
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  it.each(invalidTicked)('refuses %s on Edit before ever calling the API', async (_, values) => {
    const { putSpecs } = await openApiTokenSpecEdit({ replicable: true });
    typeInstanceSettings(values);

    submitSpecForm();

    expect(await screen.findByText(t.errorRuntimeSpecInstancesInvalid)).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });

  // The agent caps a spec at 64 instances and the backend refuses a count
  // above it; the fields carry the same bound, so the form never submits one.
  it.each([
    ['minimum', 'runtimeSpecMinInstances'],
    ['maximum', 'runtimeSpecMaxInstances'],
  ] as const)('never sends a %s above 64', async (_which, label) => {
    const { created, putSpecs } = await openFilledCreate();
    tickReplicable();
    fireEvent.change(screen.getByLabelText(t[label]), { target: { value: '65' } });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await act(async () => {
      await Promise.resolve();
    });

    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  // Both are refused by the backend too; checked first for the same reason as
  // the visible-devices pair: on Create a refused spec write would leave the
  // mapping behind without its spec.
  it('refuses a minimum above the maximum before ever calling the API', async () => {
    const { created, putSpecs } = await openFilledCreate();
    tickReplicable();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecMinInstances), { target: { value: '3' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecMaxInstances), { target: { value: '2' } });

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    expect(await screen.findByText(t.errorRuntimeSpecInstancesInvalid)).toBeInTheDocument();
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  it('refuses multiple instances on a fixed listen port before ever calling the API', async () => {
    const { created, putSpecs } = await openFilledCreate();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecListenPort), { target: { value: '9000' } });
    tickReplicable();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));

    expect(
      await screen.findByText(t.errorRuntimeSpecInstancesNeedEphemeralPort),
    ).toBeInTheDocument();
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  // The gateway flags a minimum above the real-time concurrency the audio
  // ramp measured for the spec's mapping -- a measured ceiling: that many
  // instances busy at once no longer all keep up with real time. A warning
  // only: the spec saves as it is.
  it('warns of a minimum above the measured real-time concurrency, and saves anyway', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({
      replicable: true,
      min_instances: 3,
      instances_min_exceeds_realtime: true,
    });

    expect(screen.getByText(t.runtimeSpecMinExceedsRealtime)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toMatchObject({ replicable: true, min_instances: 3 });
    expect(putSpecs[0].body).not.toHaveProperty('instances_min_exceeds_realtime');
  });

  it('shows no real-time warning for a minimum the gateway does not flag', async () => {
    await openApiTokenSpecEdit({ replicable: true, min_instances: 3 });
    expect(screen.queryByText(t.runtimeSpecMinExceedsRealtime)).not.toBeInTheDocument();
  });

  // The warning follows the minimum as typed: the save closes the editor, so
  // a warning that waited for the stored flag would never stand beside the
  // edit that causes it, and would linger under a minimum lowered below the
  // ceiling. The edited minimum is judged by the gateway's own rule against
  // the mapping's measured figures.
  async function openRealtimeSpecEdit(
    specOverrides: Partial<RuntimeSpec>,
    mappingOverrides: Partial<PortalModelMapping>,
  ) {
    const rendered = renderSection({
      mappings: [makeMapping({ id: 'map_1', ...mappingOverrides })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          replicable: true,
          ...specOverrides,
        }),
      },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    return rendered;
  }

  const measuredCeiling = {
    audio_realtime_concurrency: 2,
    audio_concurrency_limit: 'performance',
  } as const;

  function typeMinimum(value: string) {
    fireEvent.change(screen.getByLabelText(t.runtimeSpecMinInstances), { target: { value } });
  }

  it('warns as soon as the typed minimum rises above the measured ceiling, before the save', async () => {
    const { putSpecs } = await openRealtimeSpecEdit({ min_instances: 1 }, measuredCeiling);
    expect(screen.queryByText(t.runtimeSpecMinExceedsRealtime)).not.toBeInTheDocument();

    typeMinimum('3');
    expect(screen.getByText(t.runtimeSpecMinExceedsRealtime)).toBeInTheDocument();

    typeMinimum('2');
    expect(screen.queryByText(t.runtimeSpecMinExceedsRealtime)).not.toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });

  it('drops the stored warning once the typed minimum is back at the ceiling', async () => {
    await openRealtimeSpecEdit(
      { min_instances: 5, instances_min_exceeds_realtime: true },
      measuredCeiling,
    );
    expect(screen.getByText(t.runtimeSpecMinExceedsRealtime)).toBeInTheDocument();

    typeMinimum('1');
    expect(screen.queryByText(t.runtimeSpecMinExceedsRealtime)).not.toBeInTheDocument();

    typeMinimum('5');
    expect(screen.getByText(t.runtimeSpecMinExceedsRealtime)).toBeInTheDocument();
  });

  // Resources and the cap stop the ramp before the model ran out of speed:
  // the count is a lower bound, no ceiling to exceed.
  it.each(['resources', 'cap'])(
    'does not warn above a lower bound (a ramp stopped by %s)',
    async (limit) => {
      await openRealtimeSpecEdit(
        { min_instances: 1 },
        { audio_realtime_concurrency: 2, audio_concurrency_limit: limit },
      );
      typeMinimum('5');
      expect(screen.queryByText(t.runtimeSpecMinExceedsRealtime)).not.toBeInTheDocument();
    },
  );

  // The minimum is hidden with the box, and so is what is said about it.
  it('drops the real-time warning with "Multiple instances" unticked', async () => {
    await openApiTokenSpecEdit({
      replicable: true,
      min_instances: 3,
      instances_min_exceeds_realtime: true,
    });
    fireEvent.click(screen.getByLabelText(t.runtimeSpecReplicable));
    expect(screen.queryByText(t.runtimeSpecMinExceedsRealtime)).not.toBeInTheDocument();
  });

  it('opens a stored replicable spec as stored: an empty max for unlimited, parallelism 0 as 1', async () => {
    await openApiTokenSpecEdit({
      replicable: true,
      min_instances: 1,
      max_instances: 0,
      instance_parallelism: 0,
    });

    expect(screen.getByLabelText(t.runtimeSpecReplicable)).toBeChecked();
    expect(screen.getByLabelText(t.runtimeSpecMinInstances)).toHaveValue(1);
    expect(screen.getByLabelText(t.runtimeSpecMaxInstances)).toHaveValue(null);
    expect(screen.getByLabelText(t.runtimeSpecInstanceParallelism)).toHaveValue(1);
  });

  it('replays the stored settings on an untouched save, and never the two read-only figures', async () => {
    const { putSpecs } = await openApiTokenSpecEdit({
      replicable: true,
      min_instances: 2,
      max_instances: 5,
      instance_parallelism: 4,
      startup_measured_ms: 30000,
      effective_idle_timeout_seconds: 150,
    });

    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toMatchObject({
      replicable: true,
      min_instances: 2,
      max_instances: 5,
      instance_parallelism: 4,
    });
    expect(putSpecs[0].body).not.toHaveProperty('startup_measured_ms');
    expect(putSpecs[0].body).not.toHaveProperty('effective_idle_timeout_seconds');
  });

  it('shows the measured startup and the idle timeout in effect, and what 0 means for the manual field', async () => {
    await openApiTokenSpecEdit({
      replicable: true,
      startup_measured_ms: 30000,
      effective_idle_timeout_seconds: 150,
    });

    expect(screen.getByText(t.runtimeSpecAutoIdleTimeout(150, 30000))).toBeInTheDocument();
    // The idle-timeout field stays, as the manual override.
    expect(screen.getByLabelText(t.runtimeSpecIdleTimeout)).toBeInTheDocument();
    expect(screen.getByText(t.runtimeSpecIdleTimeoutOverrideHint)).toBeInTheDocument();

    fireEvent.click(screen.getByLabelText(t.runtimeSpecReplicable));

    expect(screen.queryByText(t.runtimeSpecAutoIdleTimeout(150, 30000))).not.toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecIdleTimeoutOverrideHint)).not.toBeInTheDocument();
  });

  // The startup is measured for every spec, so it is shown as soon as the box
  // is ticked. The idle timeout in effect is the one the gateway pushes for the
  // STORED spec, and for a spec stored without instances that is its manual
  // value, not an automatic one -- so ticking the box there shows the startup
  // alone until a save.
  it('shows the measured startup but no idle-timeout figure for a spec stored without instances', async () => {
    await openApiTokenSpecEdit({
      idle_timeout_seconds: 600,
      startup_measured_ms: 30000,
      effective_idle_timeout_seconds: 600,
    });
    expect(screen.queryByText(t.runtimeSpecMeasuredStartup(30000))).not.toBeInTheDocument();

    fireEvent.click(screen.getByLabelText(t.runtimeSpecReplicable));

    expect(screen.getByText(t.runtimeSpecIdleTimeoutOverrideHint)).toBeInTheDocument();
    expect(screen.getByText(t.runtimeSpecMeasuredStartup(30000))).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeSpecAutoIdleTimeout(600, 30000))).not.toBeInTheDocument();
  });

  it('says on Create, once ticked, that no startup is measured yet, and shows no idle timeout', async () => {
    await openFilledCreate();
    expect(screen.queryByText(t.runtimeSpecMeasuredStartup(0))).not.toBeInTheDocument();

    tickReplicable();

    expect(screen.getByText(t.runtimeSpecMeasuredStartup(0))).toBeInTheDocument();
    const inEffect = idleTimeoutInEffectWords();
    expect(inEffect.trim()).not.toBe('');
    expect(screen.queryByText((text) => text.includes(inEffect))).not.toBeInTheDocument();
  });

  // An agent without instance support keeps the manual 0 -- never unloaded --
  // and the gateway reports that 0 as the timeout in effect.
  it('names an idle timeout in effect of 0 as never unloaded, not as 0 s', async () => {
    await openApiTokenSpecEdit({
      replicable: true,
      startup_measured_ms: 30000,
      effective_idle_timeout_seconds: 0,
    });

    const line = screen.getByText(t.runtimeSpecAutoIdleTimeout(0, 30000));
    expect(line).toHaveTextContent(t.runtimeSpecIdleTimeoutNever);
    expect(line).not.toHaveTextContent(/: 0 s/);
  });
});

// One status row per instance (#340): every instance of a replicable spec is
// its own process, reported under the spec's id with its own instance number.
describe('RuntimeAdminSection per-instance live status', () => {
  function replicableSpec(overrides: Partial<RuntimeSpec> = {}): RuntimeSpec {
    return fullSpec({ listen_port: 0, replicable: true, min_instances: 1, ...overrides });
  }

  function instanceRow(instance: number, overrides: Partial<RuntimeStatus> = {}): RuntimeStatus {
    return makeStatus({
      spec_id: 'spec_1',
      instance,
      model: instance === 0 ? 'app-model' : `app-model#${instance}`,
      pid: 4100 + instance,
      ...overrides,
    });
  }

  function renderInstances(statusRows: RuntimeStatus[], spec: RuntimeSpec = replicableSpec()) {
    const handles = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' })],
      specsByMappingId: { map_1: spec },
      statusRows,
    });
    handles.stream.setStatus('open');
    return handles;
  }

  it('renders one row per instance, keyed by spec id and instance, with an Instance column', async () => {
    const consoleError = vi.spyOn(console, 'error');
    try {
      const { stream } = renderInstances([instanceRow(0), instanceRow(1)]);
      await openStatusTab();

      expect(await screen.findByText('4100')).toBeInTheDocument();
      expect(cellForColumn('4100', t.runtimeStatusInstance)).toHaveTextContent('#0');
      expect(cellForColumn('4101', t.runtimeStatusInstance)).toHaveTextContent('#1');

      // A later frame with a third instance must not fold any two together.
      stream.push([instanceRow(0), instanceRow(1), instanceRow(2)]);
      expect(await screen.findByText('4102')).toBeInTheDocument();
      expect(cellForColumn('4102', t.runtimeStatusInstance)).toHaveTextContent('#2');
      expect(screen.getByText('4100')).toBeInTheDocument();
      expect(screen.getByText('4101')).toBeInTheDocument();

      // Two rows under one React key is reported as a console error.
      const logged = consoleError.mock.calls.map((call) => call.map(String).join(' ')).join('\n');
      expect(logged).not.toMatch(/same key/);
    } finally {
      consoleError.mockRestore();
    }
  });

  it('reads an instance address as its upstream name: no mismatch marker on instance 1', async () => {
    renderInstances([instanceRow(0), instanceRow(1)]);
    await openStatusTab();

    await screen.findByText('4101');
    expect(screen.queryByTitle(t.runtimeStatusNameMismatch)).not.toBeInTheDocument();
  });

  // Only the exact suffix of the row's own instance is an address: on instance
  // 0 a name that merely contains a `#` is the name itself.
  it('still marks a mismatch on instance 0 whose name only looks like an address', async () => {
    renderInstances([instanceRow(0, { model: 'app-model#1' })]);
    await openStatusTab();

    await screen.findByText('4100');
    expect(screen.getByTitle(t.runtimeStatusNameMismatch)).toBeInTheDocument();
  });

  // The overrides act on the whole spec, every instance at once, so Pin and
  // Restart are offered once, on instance 0: beside instance 1 they would read
  // as acting on instance 1 alone. Stop is the exception, since it does act on
  // one instance: it sits on the highest running one.
  it('offers the spec-wide overrides once, on instance 0, and Stop on the highest instance', async () => {
    renderInstances([instanceRow(0), instanceRow(1)]);
    await openStatusTab();

    await waitFor(() =>
      expect(inRowWith('4100').getByRole('button', { name: t.runtimePinRunning })).toBeEnabled(),
    );
    expect(inRowWith('4100').getByRole('button', { name: t.runtimeRestart })).toBeInTheDocument();
    expect(
      inRowWith('4100').queryByRole('button', { name: t.runtimeStop }),
    ).not.toBeInTheDocument();
    expect(inRowWith('4101').getByRole('button', { name: t.runtimeLogs })).toBeInTheDocument();
    expect(inRowWith('4101').getByRole('button', { name: t.runtimeStop })).toBeInTheDocument();
    for (const name of [t.runtimePinRunning, t.runtimeRestart, t.runtimeStart]) {
      expect(inRowWith('4101').queryByRole('button', { name })).not.toBeInTheDocument();
    }
  });

  // Under force_stopped every instance drains at once, so they stop in any
  // order: the override may only be cleared once NO instance of the spec still
  // runs the old process -- every row stopped, or gone (a retired burst
  // instance). A clear before that lets a sibling still draining start again.
  async function startInstanceRestart(rows: RuntimeStatus[], rowText: string) {
    const handles = renderInstances(rows);
    await openStatusTab();
    await waitFor(() =>
      expect(inRowWith(rowText).getByRole('button', { name: t.runtimeRestart })).toBeEnabled(),
    );
    fireEvent.click(inRowWith(rowText).getByRole('button', { name: t.runtimeRestart }));
    await waitFor(() => expect(handles.putSpecs).toHaveLength(1));
    expect(handles.putSpecs[0].body.admin_state).toBe('force_stopped');
    await screen.findAllByText(t.runtimeRestartStopping);
    return handles;
  }

  async function settleFrames() {
    await act(async () => {
      for (let i = 0; i < 5; i++) await Promise.resolve();
    });
  }

  it("clears a restart's override only once every instance stopped: instance 0 last", async () => {
    const { putSpecs, stream } = await startInstanceRestart(
      [instanceRow(0), instanceRow(1)],
      '4100',
    );

    // Instance 1 is listed first and has stopped; instance 0 is still draining.
    stream.push([instanceRow(1, { state: 'stopped' }), instanceRow(0, { state: 'draining' })]);
    await settleFrames();
    expect(putSpecs).toHaveLength(1);

    stream.push([instanceRow(1, { state: 'stopped' }), instanceRow(0, { state: 'stopped' })]);
    await waitFor(() => expect(putSpecs).toHaveLength(2));
    expect(putSpecs[1].body.admin_state).toBe('');
  });

  it("clears a restart's override only once every instance stopped: instance 0 first", async () => {
    const { putSpecs, stream } = await startInstanceRestart(
      [instanceRow(0), instanceRow(1), instanceRow(2)],
      '4100',
    );

    // Instance 0 stopped first; its siblings still drain the old process.
    stream.push([
      instanceRow(0, { state: 'stopped' }),
      instanceRow(1, { state: 'draining' }),
      instanceRow(2, { state: 'stopped' }),
    ]);
    await settleFrames();
    expect(putSpecs).toHaveLength(1);

    // Instance 2 retired (its row is gone), instance 1 still draining.
    stream.push([instanceRow(0, { state: 'stopped' }), instanceRow(1, { state: 'draining' })]);
    await settleFrames();
    expect(putSpecs).toHaveLength(1);

    // The last sibling retired too: every remaining row is stopped.
    stream.push([instanceRow(0, { state: 'stopped' })]);
    await waitFor(() => expect(putSpecs).toHaveLength(2));
    expect(putSpecs[1].body.admin_state).toBe('');
  });

  // Instance 0 crashed and is restarting while two burst instances run: the
  // first running one speaks for the spec and carries the restart, and the
  // wait still covers every row.
  it('runs a restart without an instance-0 row on the first running instance, waiting for every row', async () => {
    const { putSpecs, stream } = await startInstanceRestart(
      [instanceRow(1), instanceRow(2)],
      '4101',
    );
    expect(
      inRowWith('4102').queryByRole('button', { name: t.runtimeRestart }),
    ).not.toBeInTheDocument();

    stream.push([instanceRow(1, { state: 'stopped' }), instanceRow(2, { state: 'draining' })]);
    await settleFrames();
    expect(putSpecs).toHaveLength(1);

    stream.push([instanceRow(1, { state: 'stopped' }), instanceRow(2, { state: 'stopped' })]);
    await waitFor(() => expect(putSpecs).toHaveLength(2));
    expect(putSpecs[1].body.admin_state).toBe('');
  });

  it("sums up a replicable spec's running instances in the launch-specs list", async () => {
    renderInstances([instanceRow(0), instanceRow(1)]);

    expect(await screen.findByText(t.runtimeInstancesSummary(2, 1, null))).toBeInTheDocument();
  });

  it('counts only running instances, and names a set maximum', async () => {
    renderInstances(
      [instanceRow(0), instanceRow(1, { state: 'starting' }), instanceRow(2)],
      replicableSpec({ min_instances: 1, max_instances: 3 }),
    );

    expect(await screen.findByText(t.runtimeInstancesSummary(2, 1, 3))).toBeInTheDocument();
  });

  it('keeps a spec that does not opt in to its single state', async () => {
    renderInstances([instanceRow(0)], fullSpec({ listen_port: 0 }));

    await screen.findByText(t.runtimeStateRunning);
    expect(screen.queryByText(t.runtimeInstancesSummary(1, 0, null))).not.toBeInTheDocument();
  });

  // A replicable spec's manual idle timeout is only an override (0 = none), so
  // the list shows the one in effect -- the one the agent unloads after.
  it('lists the idle timeout in effect for a spec stored as replicable', async () => {
    renderInstances(
      [instanceRow(0)],
      replicableSpec({ idle_timeout_seconds: 0, effective_idle_timeout_seconds: 150 }),
    );

    await screen.findByText('Alpha');
    expect(cellForColumn('Alpha', t.runtimeSpecIdleTimeout)).toHaveTextContent(/^150$/);
  });

  it('lists an idle timeout in effect of 0 as never unloaded', async () => {
    renderInstances(
      [instanceRow(0)],
      replicableSpec({ idle_timeout_seconds: 0, effective_idle_timeout_seconds: 0 }),
    );

    await screen.findByText('Alpha');
    // Awaited: the cell reads "—" until the row's spec has loaded, which comes
    // after the mapping row; a loaded runner has read it before that.
    await waitFor(() =>
      expect(cellForColumn('Alpha', t.runtimeSpecIdleTimeout)).toHaveTextContent(
        t.runtimeSpecIdleTimeoutNever,
      ),
    );
  });

  it('lists the stored idle timeout for a spec that does not opt in', async () => {
    renderInstances(
      [instanceRow(0)],
      fullSpec({ idle_timeout_seconds: 600, effective_idle_timeout_seconds: 600 }),
    );

    await screen.findByText('Alpha');
    expect(cellForColumn('Alpha', t.runtimeSpecIdleTimeout)).toHaveTextContent(/^600$/);
  });

  // Every instance writes into the spec's one log buffer, instance k's lines
  // prefixed [#k]: the spec's log view shows them all, and says so.
  it("says a replicable spec's log view shows every instance, from any instance row", async () => {
    const { logs } = renderInstances([instanceRow(0), instanceRow(1)]);
    await openStatusTab();
    await screen.findByText('4101');

    fireEvent.click(inRowWith('4101').getByRole('button', { name: t.runtimeLogs }));

    expect(logs.subscribedSpecIds).toEqual(['spec_1']);
    expect(await screen.findByText(t.runtimeLogsAllInstances)).toBeInTheDocument();
  });

  it("offers a tab per instance the spec's rows list in its log view", async () => {
    renderInstances([instanceRow(0), instanceRow(1), instanceRow(2)]);
    await openStatusTab();
    await screen.findByText('4102');

    fireEvent.click(inRowWith('4101').getByRole('button', { name: t.runtimeLogs }));

    const dialog = await screen.findByRole('dialog');
    expect(
      within(dialog)
        .getAllByRole('tab')
        .map((tab) => tab.textContent),
    ).toEqual([
      t.runtimeLogsTabAll,
      t.runtimeLogsTabInstance(0),
      t.runtimeLogsTabInstance(1),
      t.runtimeLogsTabInstance(2),
    ]);
  });

  it("opens the log view on the tab of the instance whose row's button was clicked", async () => {
    renderInstances([instanceRow(0), instanceRow(1), instanceRow(2)]);
    await openStatusTab();
    await screen.findByText('4102');

    fireEvent.click(inRowWith('4102').getByRole('button', { name: t.runtimeLogs }));

    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByRole('tab', { name: t.runtimeLogsTabInstance(2) })).toHaveAttribute(
      'aria-selected',
      'true',
    );
  });

  it('says nothing about instances in the log view of a spec that does not opt in', async () => {
    renderInstances([instanceRow(0)], fullSpec({ listen_port: 0 }));
    await openStatusTab();
    await screen.findByText('4100');

    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeLogs }));

    expect(await screen.findByText(t.runtimeLogsIntro)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeLogsAllInstances)).not.toBeInTheDocument();
    expect(within(screen.getByRole('dialog')).queryAllByRole('tab')).toHaveLength(0);
  });

  // The gateway's representative-row rule: a running instance speaks for the
  // spec before an instance 0 that does not run yet, so the chip agrees with
  // the models catalog and a serving model never reads as down.
  it('shows a running instance as the spec state while instance 0 is still starting', async () => {
    renderInstances([instanceRow(0, { state: 'starting' }), instanceRow(1)]);

    await screen.findByText(t.runtimeInstancesSummary(1, 1, null));
    const cell = cellForColumn('Alpha', t.runtimeLiveStatus);
    // The chip itself, not the cell's text: the summary line under it says
    // "1 läuft", so a text match on the cell for "Läuft" holds or fails only
    // by letter case.
    const chips = cell.querySelectorAll('[data-status]');
    expect(chips).toHaveLength(1);
    expect(chips[0].textContent).toBe(t.runtimeStateRunning);
  });

  // The override actions build their PUT from the loaded spec: a replicable
  // spec's instance settings must ride along verbatim, or a Pin would
  // silently turn a spec of several instances back into one.
  it("replays a replicable spec's instance settings on an override click", async () => {
    const spec = replicableSpec({
      min_instances: 2,
      max_instances: 5,
      instance_parallelism: 3,
      startup_measured_ms: 30000,
      effective_idle_timeout_seconds: 150,
    });
    const { putSpecs } = renderInstances([instanceRow(0), instanceRow(1)], spec);
    await openStatusTab();
    await waitFor(() =>
      expect(inRowWith('4100').getByRole('button', { name: t.runtimePinRunning })).toBeEnabled(),
    );

    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimePinRunning }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toMatchObject({
      admin_state: 'force_running',
      replicable: true,
      min_instances: 2,
      max_instances: 5,
      instance_parallelism: 3,
    });
    expect(putSpecs[0].body).toEqual(expectedBody(spec, 'force_running'));
  });
});

describe('RuntimeAdminSection live-status Start, Stop and Pin', () => {
  // An agent that declares what Start and Stop need: the default report
  // declares nothing.
  const stopReport = makeReport({
    agent_features: ['runtime_manager', 'runtime_ensure', 'runtime_instances', 'runtime_stop'],
  });

  function instanceRow(instance: number, overrides: Partial<RuntimeStatus> = {}): RuntimeStatus {
    return makeStatus({
      spec_id: 'spec_1',
      instance,
      model: instance === 0 ? 'app-model' : `app-model#${instance}`,
      pid: 4100 + instance,
      ...overrides,
    });
  }

  function renderActions(
    statusRows: RuntimeStatus[],
    spec: RuntimeSpec,
    extra: Partial<Parameters<typeof renderSection>[0]> = {},
  ) {
    const handles = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' })],
      specsByMappingId: { map_1: spec },
      statusRows,
      report: stopReport,
      ...extra,
    });
    handles.stream.setStatus('open');
    return handles;
  }

  // A spec that keeps nothing up: not pinned, no override, not replicable.
  const single = () => fullSpec({ pinned: false });
  const replicable = (overrides: Partial<RuntimeSpec> = {}) =>
    fullSpec({
      pinned: false,
      listen_port: 0,
      replicable: true,
      min_instances: 0,
      max_instances: 4,
      ...overrides,
    });

  // The spec's rows have settled once the log view's neighbours rendered: the
  // per-mapping spec GET lands after the first paint.
  async function waitForRowActions(rowText: string, name: string) {
    // An inline action marks itself disabled with aria-disabled (IconAction),
    // which toBeEnabled does not read.
    await waitFor(() =>
      expect(inRowWith(rowText).getByRole('button', { name })).not.toHaveAttribute('aria-disabled'),
    );
  }

  it('offers Start and Pin as stopped on a stopped single instance, and no Stop', async () => {
    renderActions([instanceRow(0, { state: 'stopped' })], single());
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStart);

    const row = inRowWith('4100');
    expect(row.getByRole('button', { name: t.runtimeLogs })).toBeInTheDocument();
    expect(row.getByRole('button', { name: t.runtimePinStopped })).not.toHaveAttribute(
      'aria-disabled',
    );
    expect(row.queryByRole('button', { name: t.runtimeStop })).not.toBeInTheDocument();
    expect(row.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();
    // The persistent row overrides are gone; Pin and Clear override replace them.
    expect(row.queryByRole('button', { name: t.runtimeForceStart })).not.toBeInTheDocument();
    expect(row.queryByRole('button', { name: t.runtimeForceStop })).not.toBeInTheDocument();
  });

  it('offers Stop and Pin as running on a running single instance, and no Start', async () => {
    renderActions([instanceRow(0)], single());
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStop);

    const row = inRowWith('4100');
    expect(row.getByRole('button', { name: t.runtimePinRunning })).not.toHaveAttribute(
      'aria-disabled',
    );
    expect(row.queryByRole('button', { name: t.runtimeStart })).not.toBeInTheDocument();
    expect(row.queryByRole('button', { name: t.runtimePinStopped })).not.toBeInTheDocument();
    expect(row.getByRole('button', { name: t.runtimeRestart })).toBeInTheDocument();
  });

  it('treats a starting single instance as live: Stop, no Start', async () => {
    renderActions([instanceRow(0, { state: 'starting' })], single());
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStop);
    expect(
      inRowWith('4100').queryByRole('button', { name: t.runtimeStart }),
    ).not.toBeInTheDocument();
  });

  it('Start POSTs the mapping and says the instance runs', async () => {
    const { fakeApi, putSpecs } = renderActions([instanceRow(0, { state: 'stopped' })], single());
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStart);

    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStart }));

    await waitFor(() => expect(fakeApi.startRuntime).toHaveBeenCalledTimes(1));
    expect(fakeApi.startRuntime).toHaveBeenCalledWith('map_1');
    expect(await screen.findByText(t.runtimeStartedRunning('Alpha'))).toBeInTheDocument();
    // Transient: nothing is written to the spec.
    expect(putSpecs).toHaveLength(0);
  });

  it('a 202 starting says the instance is starting and the rows show its progress', async () => {
    renderActions([instanceRow(0), instanceRow(1)], replicable(), {
      startRuntime: async () => ({ instance: 2, state: 'starting' }),
    });
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStart);

    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStart }));

    expect(await screen.findByText(t.runtimeStartedStarting('Alpha #2'))).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeStartedRunning('Alpha #2'))).not.toBeInTheDocument();
  });

  describe('on a cluster head', () => {
    const clusterHead = (overrides: Partial<RuntimeSpec> = {}) =>
      fullSpec({ pinned: false, cluster_enabled: true, ...overrides });

    async function clickStop() {
      const view = renderActions([instanceRow(0)], clusterHead());
      await openStatusTab();
      await waitForRowActions('4100', t.runtimeStop);
      fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStop }));
      return view;
    }

    it('asks first, offers stopping the members (off by default) and sends a plain stop', async () => {
      const { fakeApi } = await clickStop();
      const dialog = await screen.findByRole('dialog');
      expect(fakeApi.stopRuntime).not.toHaveBeenCalled();
      const box = within(dialog).getByRole('checkbox', { name: t.runtimeStopMembersToo });
      expect(box).not.toBeChecked();
      fireEvent.click(within(dialog).getByRole('button', { name: t.runtimeStop }));
      await waitFor(() => expect(fakeApi.stopRuntime).toHaveBeenCalledTimes(1));
      expect(fakeApi.stopRuntime).toHaveBeenCalledWith('map_1', 0);
    });

    it('sends stop_members once the checkbox is ticked', async () => {
      const { fakeApi } = await clickStop();
      const dialog = await screen.findByRole('dialog');
      fireEvent.click(within(dialog).getByRole('checkbox', { name: t.runtimeStopMembersToo }));
      fireEvent.click(within(dialog).getByRole('button', { name: t.runtimeStop }));
      await waitFor(() => expect(fakeApi.stopRuntime).toHaveBeenCalledWith('map_1', 0, true));
    });

    it('says a start was asked for until the start shows, then shows its progress', async () => {
      let answer: (a: { instance: number; state: 'starting' }) => void = () => {};
      const { fakeApi, storedSpecs } = renderActions(
        [instanceRow(0, { state: 'stopped' })],
        clusterHead({ cluster_status: { state: 'cold', members: [] } }),
        { startRuntime: () => new Promise((resolve) => (answer = resolve)) },
      );
      await openStatusTab();
      await waitForRowActions('4100', t.runtimeStart);
      fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStart }));
      expect(await screen.findByTestId('cluster-start-requested')).toHaveTextContent(
        t.clusterStartRequested,
      );
      expect(fakeApi.startRuntime).toHaveBeenCalledWith('map_1');

      storedSpecs.map_1 = clusterHead({
        cluster_status: {
          state: 'forming',
          phase: 'members_starting',
          members: [{ position: 0, state: 'starting' }],
        },
      });
      await act(async () => answer({ instance: 0, state: 'starting' }));
      await waitFor(() =>
        expect(screen.queryByTestId('cluster-start-requested')).not.toBeInTheDocument(),
      );
      expect(
        within(screen.getByTestId('cluster-progress-compact')).getByText(
          t.clusterPhaseMembersStarting,
        ),
      ).toBeInTheDocument();
    });

    it('keeps the notice and the fast re-read while an accepted start does not show yet', async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      try {
        const { fakeApi, storedSpecs } = renderActions(
          [instanceRow(0, { state: 'stopped' })],
          clusterHead({ cluster_status: { state: 'cold', members: [] } }),
          { startRuntime: async () => ({ instance: 0, state: 'starting' as const }) },
        );
        await openStatusTab();
        await waitForRowActions('4100', t.runtimeStart);
        fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStart }));
        // The start is accepted, but the reads after it still say cold.
        await act(async () => {
          await vi.advanceTimersByTimeAsync(CLUSTER_START_REFRESH_MS + 100);
        });
        expect(screen.getByTestId('cluster-start-requested')).toBeInTheDocument();
        const reads = fakeApi.runtimeSpec.mock.calls.length;
        await act(async () => {
          await vi.advanceTimersByTimeAsync(CLUSTER_START_REFRESH_MS);
        });
        expect(fakeApi.runtimeSpec.mock.calls).toHaveLength(reads + 1);

        storedSpecs.map_1 = clusterHead({
          cluster_status: { state: 'forming', phase: 'members_starting', members: [] },
        });
        await act(async () => {
          await vi.advanceTimersByTimeAsync(CLUSTER_START_REFRESH_MS);
        });
        expect(screen.queryByTestId('cluster-start-requested')).not.toBeInTheDocument();
      } finally {
        vi.useRealTimers();
      }
    });

    it('gives up the notice of an accepted start that never shows', async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      try {
        renderActions(
          [instanceRow(0, { state: 'stopped' })],
          clusterHead({ cluster_status: { state: 'cold', members: [] } }),
          { startRuntime: async () => ({ instance: 0, state: 'starting' as const }) },
        );
        await openStatusTab();
        await waitForRowActions('4100', t.runtimeStart);
        fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStart }));
        expect(await screen.findByTestId('cluster-start-requested')).toBeInTheDocument();
        await act(async () => {
          await vi.advanceTimersByTimeAsync(CLUSTER_START_NOTICE_MS + 100);
        });
        expect(screen.queryByTestId('cluster-start-requested')).not.toBeInTheDocument();
      } finally {
        vi.useRealTimers();
      }
    });

    it('does not take a head still formed from before as the new start', async () => {
      let answer: (a: { instance: number; state: 'starting' }) => void = () => {};
      const { storedSpecs } = renderActions(
        [instanceRow(0, { state: 'stopped' })],
        clusterHead({ cluster_status: { state: 'formed', phase: 'formed', members: [] } }),
        { startRuntime: () => new Promise((resolve) => (answer = resolve)) },
      );
      await openStatusTab();
      await waitForRowActions('4100', t.runtimeStart);
      fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStart }));
      const notice = await screen.findByTestId('cluster-start-requested');
      // Announced politely by screen readers.
      expect(notice.closest('[role="status"]')).toHaveAttribute('aria-live', 'polite');
      await act(async () => {
        await Promise.resolve();
      });
      expect(screen.getByTestId('cluster-start-requested')).toBeInTheDocument();

      storedSpecs.map_1 = clusterHead({
        cluster_status: { state: 'forming', phase: 'members_starting', members: [] },
      });
      await act(async () => answer({ instance: 0, state: 'starting' }));
      await waitFor(() =>
        expect(screen.queryByTestId('cluster-start-requested')).not.toBeInTheDocument(),
      );
    });

    it('drops the start notice when the start is refused', async () => {
      renderActions(
        [instanceRow(0, { state: 'stopped' })],
        clusterHead({ cluster_status: { state: 'cold', members: [] } }),
        {
          startRuntime: () =>
            Promise.reject(new PortalApiError(503, 'runtime.cluster_unavailable', 'no')),
        },
      );
      await openStatusTab();
      await waitForRowActions('4100', t.runtimeStart);
      fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStart }));
      expect(await screen.findByText(/runtime\.cluster_unavailable/)).toBeInTheDocument();
      expect(screen.queryByTestId('cluster-start-requested')).not.toBeInTheDocument();
    });

    it('stops nothing when the dialog is cancelled', async () => {
      const { fakeApi } = await clickStop();
      const dialog = await screen.findByRole('dialog');
      fireEvent.click(within(dialog).getByRole('button', { name: t.cancel }));
      expect(fakeApi.stopRuntime).not.toHaveBeenCalled();
    });
  });

  it('Stop POSTs the mapping and the instance index and says it is stopping', async () => {
    const { fakeApi, putSpecs } = renderActions([instanceRow(0)], single());
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStop);

    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStop }));

    await waitFor(() => expect(fakeApi.stopRuntime).toHaveBeenCalledTimes(1));
    expect(fakeApi.stopRuntime).toHaveBeenCalledWith('map_1', 0);
    expect(await screen.findByText(t.runtimeStopStopping('Alpha'))).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });

  it('says an instance that has no process is already stopped', async () => {
    renderActions([instanceRow(0)], single(), {
      stopRuntime: async (_m, instance) => ({ instance, state: 'stopped' }),
    });
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStop);

    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStop }));

    expect(await screen.findByText(t.runtimeStopStopped('Alpha'))).toBeInTheDocument();
  });

  it('keeps Start on the primary row of a replicable spec, Stop on the highest instance only', async () => {
    const { fakeApi } = renderActions(
      [instanceRow(0), instanceRow(1), instanceRow(2, { state: 'starting' })],
      replicable(),
    );
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStart);

    const primary = inRowWith('4100');
    // Its hover says it starts one more instance.
    expect(primary.getByRole('button', { name: t.runtimeStart })).toHaveAccessibleDescription(
      t.runtimeStartMore,
    );
    expect(primary.queryByRole('button', { name: t.runtimeStop })).not.toBeInTheDocument();
    expect(primary.getByRole('button', { name: t.runtimePinRunning })).toBeInTheDocument();

    // The middle instance carries only the log view.
    const middle = inRowWith('4101');
    expect(middle.getAllByRole('button').map((b) => b.getAttribute('aria-label'))).toEqual([
      t.runtimeLogs,
    ]);

    const highest = inRowWith('4102');
    expect(highest.getByRole('button', { name: t.runtimeStop })).not.toHaveAttribute(
      'aria-disabled',
    );
    expect(highest.queryByRole('button', { name: t.runtimeStart })).not.toBeInTheDocument();
    expect(highest.queryByRole('button', { name: t.runtimePinRunning })).not.toBeInTheDocument();

    fireEvent.click(highest.getByRole('button', { name: t.runtimeStop }));
    await waitFor(() => expect(fakeApi.stopRuntime).toHaveBeenCalledWith('map_1', 2));
  });

  it('says nothing on the Start hover of a replicable spec with nothing running', async () => {
    renderActions([instanceRow(0, { state: 'stopped' })], replicable());
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStart);

    expect(
      inRowWith('4100').getByRole('button', { name: t.runtimeStart }),
    ).not.toHaveAccessibleDescription(t.runtimeStartMore);
  });

  it('keeps every action of a replicable primary row inline, one click each', async () => {
    renderActions([instanceRow(0)], replicable());
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStart);

    expect(
      inRowWith('4100')
        .getAllByRole('button')
        .map((b) => b.getAttribute('aria-label')),
    ).toEqual([
      t.runtimeLogs,
      t.runtimeStart,
      t.runtimeStop,
      t.runtimePinRunning,
      t.runtimeRestart,
    ]);
  });

  it('disables Start at max_instances and says why', async () => {
    const { fakeApi } = renderActions(
      [instanceRow(0), instanceRow(1)],
      replicable({ max_instances: 2 }),
    );
    await openStatusTab();
    await waitFor(() =>
      expect(inRowWith('4100').getByRole('button', { name: t.runtimeStart })).toHaveAttribute(
        'aria-disabled',
        'true',
      ),
    );
    const start = inRowWith('4100').getByRole('button', { name: t.runtimeStart });
    expect(start).toHaveAccessibleDescription(t.runtimeStartMaxInstances(2));
    fireEvent.click(start);
    expect(fakeApi.startRuntime).not.toHaveBeenCalled();
  });

  it('counts an instance that still drains as taken in the max_instances hover', () => {
    for (const m of [messages.de, messages.en]) {
      expect(m.runtimeStartMaxInstances(2)).not.toBe(m.runtimeStartMaxInstances(1));
    }
    expect(messages.en.runtimeStartMaxInstances(2)).toMatch(/still shutting down/);
    expect(messages.en.errorRuntimeMaxInstancesReached).toMatch(/still shutting down/);
    expect(messages.de.runtimeStartMaxInstances(2)).toMatch(/fahren noch herunter/);
    expect(messages.de.errorRuntimeMaxInstancesReached).toMatch(/fahren noch herunter/);
  });

  it('disables a Start of one more instance on an agent without runtime_instances', async () => {
    const { fakeApi } = renderActions([instanceRow(0)], replicable(), {
      report: makeReport({ agent_features: ['runtime_manager', 'runtime_ensure', 'runtime_stop'] }),
    });
    await openStatusTab();
    await waitFor(() =>
      expect(inRowWith('4100').getByRole('button', { name: t.runtimeStart })).toHaveAttribute(
        'aria-disabled',
        'true',
      ),
    );
    const start = inRowWith('4100').getByRole('button', { name: t.runtimeStart });
    expect(start).toHaveAccessibleDescription(t.runtimeStartFeatureMissing);
    fireEvent.click(start);
    expect(fakeApi.startRuntime).not.toHaveBeenCalled();
  });

  it('disables Stop on the next instance down while a higher one still drains', async () => {
    const { fakeApi } = renderActions(
      [instanceRow(0), instanceRow(1), instanceRow(2, { state: 'draining' })],
      replicable(),
    );
    await openStatusTab();
    await waitFor(() =>
      expect(inRowWith('4101').getByRole('button', { name: t.runtimeStop })).toHaveAttribute(
        'aria-disabled',
        'true',
      ),
    );
    const stop = inRowWith('4101').getByRole('button', { name: t.runtimeStop });
    expect(stop).toHaveAccessibleDescription(t.runtimeStopHigherDraining);
    fireEvent.click(stop);
    expect(fakeApi.stopRuntime).not.toHaveBeenCalled();
    expect(
      inRowWith('4102').queryByRole('button', { name: t.runtimeStop }),
    ).not.toBeInTheDocument();
  });

  it('holds Start and Stop while an override write runs', async () => {
    const { fakeApi } = renderActions([instanceRow(0)], replicable());
    await openStatusTab();
    await waitForRowActions('4100', t.runtimePinRunning);
    await waitForRowActions('4100', t.runtimeStart);
    await waitForRowActions('4100', t.runtimeStop);

    // The Pin's PUT never answers, so the override lock stays on.
    fakeApi.putRuntimeSpec.mockImplementationOnce(() => new Promise<RuntimeSpec>(() => {}));
    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimePinRunning }));

    for (const name of [t.runtimeStart, t.runtimeStop]) {
      await waitFor(() =>
        expect(inRowWith('4100').getByRole('button', { name })).toHaveAttribute(
          'aria-disabled',
          'true',
        ),
      );
      fireEvent.click(inRowWith('4100').getByRole('button', { name }));
    }
    expect(fakeApi.startRuntime).not.toHaveBeenCalled();
    expect(fakeApi.stopRuntime).not.toHaveBeenCalled();
  });

  it('disables Start on a spec pinned as stopped and says to clear the override first', async () => {
    const { fakeApi } = renderActions(
      [instanceRow(0, { state: 'stopped' })],
      fullSpec({ pinned: false, admin_state: 'force_stopped' }),
    );
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeClearOverride);

    const start = inRowWith('4100').getByRole('button', { name: t.runtimeStart });
    expect(start).toHaveAttribute('aria-disabled', 'true');
    expect(start).toHaveAccessibleDescription(t.runtimeStartForceStopped);
    fireEvent.click(start);
    expect(fakeApi.startRuntime).not.toHaveBeenCalled();
    // An override is set: nothing to pin.
    expect(
      inRowWith('4100').queryByRole('button', { name: t.runtimePinStopped }),
    ).not.toBeInTheDocument();
  });

  it.each([
    ['pinned', fullSpec({ pinned: true })],
    ['force_running', fullSpec({ pinned: false, admin_state: 'force_running' })],
  ])('disables Stop on the instance a %s spec keeps up, naming the ways out', async (_, spec) => {
    const { fakeApi } = renderActions([instanceRow(0)], spec);
    await openStatusTab();
    await waitFor(() =>
      expect(inRowWith('4100').getByRole('button', { name: t.runtimeStop })).toHaveAttribute(
        'aria-disabled',
        'true',
      ),
    );
    const stop = inRowWith('4100').getByRole('button', { name: t.runtimeStop });
    expect(stop).toHaveAccessibleDescription(t.runtimeStopProtected);
    fireEvent.click(stop);
    expect(fakeApi.stopRuntime).not.toHaveBeenCalled();
  });

  it('disables Stop on an instance below min_instances, and offers it above', async () => {
    renderActions([instanceRow(0), instanceRow(1)], replicable({ min_instances: 2 }));
    await openStatusTab();
    await waitFor(() =>
      expect(inRowWith('4101').getByRole('button', { name: t.runtimeStop })).toHaveAttribute(
        'aria-disabled',
        'true',
      ),
    );
    expect(
      inRowWith('4101').getByRole('button', { name: t.runtimeStop }),
    ).toHaveAccessibleDescription(t.runtimeStopProtected);
  });

  it('names the ways out of a protected instance in both locales', () => {
    for (const m of [messages.de, messages.en]) {
      expect(m.runtimeStopProtected).toContain(m.runtimeClearOverride);
      expect(m.runtimeStopProtected).toContain(m.runtimeSpecMinInstances);
      // The way to force_stopped there is the form's override select: the row
      // offers "Pin as running" while the instance runs, never "Pin as stopped".
      expect(m.runtimeStopProtected).toContain(m.runtimeSpecAdminState);
      expect(m.runtimeStopProtected).toContain(m.runtimeForceStop);
      expect(m.runtimeStopProtected).not.toContain(m.runtimePinStopped);
    }
    expect(messages.de.runtimeStopProtected).toContain('Angeheftet');
    expect(messages.en.runtimeStopProtected).toContain('Pinned');
  });

  it('disables Stop when the agent does not declare runtime_stop', async () => {
    const { fakeApi } = renderActions([instanceRow(0)], single(), {
      report: makeReport({ agent_features: ['runtime_manager'] }),
    });
    await openStatusTab();
    await waitFor(() =>
      expect(inRowWith('4100').getByRole('button', { name: t.runtimeStop })).toHaveAttribute(
        'aria-disabled',
        'true',
      ),
    );
    const stop = inRowWith('4100').getByRole('button', { name: t.runtimeStop });
    expect(stop).toHaveAccessibleDescription(t.runtimeStopFeatureMissing);
    fireEvent.click(stop);
    expect(fakeApi.stopRuntime).not.toHaveBeenCalled();
  });

  it.each([
    ['running', instanceRow(0), 'runtimePinRunning', 'force_running'],
    ['stopped', instanceRow(0, { state: 'stopped' }), 'runtimePinStopped', 'force_stopped'],
  ] as const)(
    'Pin on a %s spec reads %s and writes %s through the full-spec PUT',
    async (_, statusRow, labelKey, adminState) => {
      const spec = single();
      const { putSpecs } = renderActions([statusRow], spec);
      await openStatusTab();
      await waitForRowActions('4100', t[labelKey]);

      fireEvent.click(inRowWith('4100').getByRole('button', { name: t[labelKey] }));

      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].mappingId).toBe('map_1');
      expect(putSpecs[0].body).toEqual(expectedBody(spec, adminState));
    },
  );

  it('disables Start while its request is in flight, and enables it again after', async () => {
    let finish: (v: { instance: number; state: 'running' }) => void = () => {};
    const { fakeApi } = renderActions([instanceRow(0)], replicable(), {
      startRuntime: () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    });
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStart);

    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStart }));
    await waitFor(() =>
      expect(inRowWith('4100').getByRole('button', { name: t.runtimeStart })).toHaveAttribute(
        'aria-disabled',
        'true',
      ),
    );
    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStart }));
    expect(fakeApi.startRuntime).toHaveBeenCalledTimes(1);
    // Stop waits too: a stop of the instance the start is waiting on would
    // fail that start, and its toast would then blame a lack of room. Pin
    // stays usable.
    const stop = inRowWith('4100').getByRole('button', { name: t.runtimeStop });
    expect(stop).toHaveAttribute('aria-disabled', 'true');
    fireEvent.click(stop);
    expect(fakeApi.stopRuntime).not.toHaveBeenCalled();
    expect(
      inRowWith('4100').getByRole('button', { name: t.runtimePinRunning }),
    ).not.toHaveAttribute('aria-disabled');

    await act(async () => finish({ instance: 1, state: 'running' }));
    await waitForRowActions('4100', t.runtimeStart);
    await waitForRowActions('4100', t.runtimeStop);
  });

  it('disables Stop while its request is in flight', async () => {
    let finish: (v: { instance: number; state: 'stopping' }) => void = () => {};
    const { fakeApi } = renderActions([instanceRow(0)], single(), {
      stopRuntime: () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    });
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStop);

    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStop }));
    await waitFor(() =>
      expect(inRowWith('4100').getByRole('button', { name: t.runtimeStop })).toHaveAttribute(
        'aria-disabled',
        'true',
      ),
    );
    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStop }));
    expect(fakeApi.stopRuntime).toHaveBeenCalledTimes(1);

    await act(async () => finish({ instance: 0, state: 'stopping' }));
    await waitForRowActions('4100', t.runtimeStop);
  });

  it.each([
    [409, 'runtime.admin_stopped'],
    [409, 'runtime.max_instances_reached'],
    [409, 'runtime.instance_no_capacity'],
    [409, 'runtime.instance_demand_unknown'],
    [409, 'runtime_spec.server_benchmarking'],
    [404, 'runtime.model_not_managed'],
    [404, 'runtime_spec.not_found'],
    [500, 'runtime.action_failed'],
    [502, 'runtime.start_failed'],
    [502, 'runtime.not_permitted'],
    [502, 'runtime.upstream_gone'],
    [502, 'runtime.agent_error'],
    [503, 'runtime.agent_unavailable'],
    [503, 'runtime.admission_blocked'],
    [504, 'runtime.start_timeout'],
    [504, 'runtime.agent_timeout'],
  ] as const)('shows a start refused with %i %s as its translated label', async (status, code) => {
    renderActions([instanceRow(0, { state: 'stopped' })], single(), {
      startRuntime: async () => {
        throw new PortalApiError(status, code, 'raw server text');
      },
    });
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStart);

    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStart }));

    const label = t[errorLabelByCode[code]!];
    expect(await screen.findByText(`${code}: ${label}`)).toBeInTheDocument();
    expect(screen.queryByText(/raw server text/)).not.toBeInTheDocument();
    // The action is usable again.
    await waitForRowActions('4100', t.runtimeStart);
  });

  it.each([
    [400, 'runtime.instance_invalid'],
    [409, 'runtime.instance_protected'],
    [409, 'runtime.instance_not_highest'],
    [409, 'runtime_spec.server_benchmarking'],
    [404, 'runtime.model_not_managed'],
    [502, 'runtime.upstream_gone'],
    [502, 'runtime.agent_error'],
    [503, 'runtime.agent_unavailable'],
    [504, 'runtime.agent_timeout'],
  ] as const)('shows a stop refused with %i %s as its translated label', async (status, code) => {
    renderActions([instanceRow(0)], single(), {
      stopRuntime: async () => {
        throw new PortalApiError(status, code, 'raw server text');
      },
    });
    await openStatusTab();
    await waitForRowActions('4100', t.runtimeStop);

    fireEvent.click(inRowWith('4100').getByRole('button', { name: t.runtimeStop }));

    const label = t[errorLabelByCode[code]!];
    expect(await screen.findByText(`${code}: ${label}`)).toBeInTheDocument();
    expect(screen.queryByText(/raw server text/)).not.toBeInTheDocument();
  });

  it.each([
    ['start', 'runtime_ensure'],
    ['start', 'runtime_instances'],
    ['stop', 'runtime_stop'],
  ] as const)('names the missing feature when a %s is refused for %s', async (action, feature) => {
    const refuse = async (): Promise<never> => {
      throw new PortalApiError(409, 'runtime.agent_feature_missing', 'raw', feature);
    };
    renderActions(
      [instanceRow(0, { state: action === 'start' ? 'stopped' : 'running' })],
      single(),
      action === 'start' ? { startRuntime: refuse } : { stopRuntime: refuse },
    );
    await openStatusTab();
    const name = action === 'start' ? t.runtimeStart : t.runtimeStop;
    await waitForRowActions('4100', name);

    fireEvent.click(inRowWith('4100').getByRole('button', { name }));

    expect(
      await screen.findByText(
        `runtime.agent_feature_missing: ${t.errorRuntimeAgentFeatureMissingNamed(feature)}`,
      ),
    ).toBeInTheDocument();
  });

  it('offers neither Start nor Stop nor Pin in file mode', async () => {
    renderSection({
      report: fileModeReport({ specs: [] }, {}, { agent_features: ['runtime_stop'] }),
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: single() },
      statusRows: [instanceRow(0)],
    }).stream.setStatus('open');
    await openStatusTab();
    await waitFor(() =>
      expect(inRowWith('4100').getByRole('button', { name: t.runtimeLogs })).toBeInTheDocument(),
    );
    for (const name of [t.runtimeStart, t.runtimeStop, t.runtimePinRunning, t.runtimePinStopped]) {
      expect(inRowWith('4100').queryByRole('button', { name })).not.toBeInTheDocument();
    }
  });

  it('carries every new live-status action text in both locales, worded apart', () => {
    const keys = [
      'runtimeStart',
      'runtimeStop',
      'runtimePinRunning',
      'runtimePinStopped',
      'runtimeStartMore',
      'runtimeStartForceStopped',
      'runtimeStopProtected',
      'runtimeStopFeatureMissing',
      'runtimeStopHigherDraining',
      'runtimeStartFeatureMissing',
    ] as const;
    for (const key of keys) {
      expect(messages.de[key].length, key).toBeGreaterThan(0);
      expect(messages.en[key].length, key).toBeGreaterThan(0);
      expect(messages.de[key], key).not.toBe(messages.en[key]);
    }
    const fns = [
      'runtimeStartMaxInstances',
      'runtimeStartedRunning',
      'runtimeStartedStarting',
      'runtimeStopStopping',
      'runtimeStopStopped',
    ] as const;
    for (const key of fns) {
      expect(messages.de[key](3 as never), key).not.toBe(messages.en[key](3 as never));
    }
    expect(messages.de.runtimeStart).toBe('Starten');
    expect(messages.en.runtimeStart).toBe('Start');
    expect(messages.de.runtimeStop).toBe('Stoppen');
    expect(messages.en.runtimeStop).toBe('Stop');
    expect(messages.de.runtimePinRunning).toBe('Laufend anheften');
    expect(messages.en.runtimePinRunning).toBe('Pin as running');
    expect(messages.de.runtimePinStopped).toBe('Gestoppt anheften');
    expect(messages.en.runtimePinStopped).toBe('Pin as stopped');
    expect(messages.de.runtimeStartForceStopped).toBe(
      'Gestoppt angeheftet – erst Übersteuerung aufheben',
    );
    // The 202's text says the instance starts and where its progress shows.
    expect(messages.en.runtimeStartedStarting('X')).toMatch(/starting/);
    expect(messages.en.runtimeStartedStarting('X')).toMatch(/status rows/);
  });
});

// The spec PUT is a full document: a save without the cluster fields turns
// the cluster off and clears its membership. Every save from the form must
// therefore carry them, a member the caller cannot see included.
describe('RuntimeAdminSection cluster head round trip', () => {
  const visibleMember = {
    position: 0,
    server_id: 'srv_b',
    server_name: 'Beta',
    member_spec_id: '',
    gpus: [{ vendor: '' as const, index: 1, vram_estimate_mb: 8000, vram_measured_mb: 7000 }],
    threads: 8,
    cache_enabled: true,
    device_backend: 'cuda' as const,
    ram_estimate_mb: 1024,
    ram_measured_mb: 900,
    stale: false,
    port: 26001,
    visible: true,
  };
  const hiddenMember = {
    position: 1,
    server_id: '',
    server_name: '',
    member_spec_id: '',
    gpus: [],
    threads: 0,
    cache_enabled: false,
    device_backend: '' as const,
    ram_estimate_mb: 0,
    ram_measured_mb: 0,
    stale: false,
    port: 0,
    visible: false,
  };
  function headSpec(overrides: Partial<RuntimeSpec> = {}): RuntimeSpec {
    return makeSpec({
      configured: true,
      id: 'spec_head',
      mapping_id: 'map_1',
      enabled: true,
      type: 'llama_cpp',
      binary: '/opt/llama/llama-server',
      args: ['-m', '/m.gguf', '--rpc', '${RPC_SERVERS}', '--device', '${DEVICES}'],
      startup_timeout_seconds: 900,
      device_backend: 'cuda',
      cluster_enabled: true,
      member_mode: 'automatic',
      cluster_network: 'lan',
      rpc_transport: 'direct',
      lan_exposure_ack: true,
      cluster_members: [visibleMember, hiddenMember],
      cluster_network_default: '',
      cluster_transport_default: 'direct',
      cluster_warnings: ['cluster_member_gpu_overlap'],
      cluster_vram_total_mb: 16000,
      cluster_ram_total_mb: 4096,
      cluster_totals_complete: false,
      ...overrides,
    });
  }

  async function openEditAndSave(spec: RuntimeSpec) {
    const view = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    return view;
  }

  it('keeps the edit form, members included, when the spec save is refused, and saves again', async () => {
    const { fakeApi, putSpecs, updatedMappings } = await openEditAndSave(headSpec());
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'renamed' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecWorkDir), {
      target: { value: '/srv/models' },
    });
    fakeApi.putRuntimeSpec.mockRejectedValueOnce(
      new PortalApiError(400, 'runtime_spec.cluster_member_no_matching_binary', 'server "Beta"'),
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(
      await screen.findByText(new RegExp(t.errorClusterMemberNoMatchingBinary)),
    ).toBeInTheDocument();

    // Still the form, with every entry: the typed fields and the members.
    expect((screen.getByLabelText(t.runtimeSpecWorkDir) as HTMLInputElement).value).toBe(
      '/srv/models',
    );
    expect((screen.getByLabelText(t.mappingAppName) as HTMLInputElement).value).toBe('renamed');
    expect(screen.getByText(t.clusterMemberHidden)).toBeInTheDocument();
    expect(screen.getAllByTestId('cluster-member-row')).toHaveLength(2);
    // The mapping PATCH landed before the refusal.
    expect(updatedMappings).toEqual([{ id: 'map_1', body: { app_model_name: 'renamed' } }]);

    // The second save goes through: the same name again, then the spec.
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(updatedMappings).toEqual([
      { id: 'map_1', body: { app_model_name: 'renamed' } },
      { id: 'map_1', body: { app_model_name: 'renamed' } },
    ]);
    expect(putSpecs[0].mappingId).toBe('map_1');
    expect(putSpecs[0].body).toMatchObject({
      work_dir: '/srv/models',
      cluster_enabled: true,
      cluster_members: [visibleMember, hiddenMember],
    });
    await waitFor(() =>
      expect(screen.queryByLabelText(t.runtimeSpecWorkDir)).not.toBeInTheDocument(),
    );
  });

  it('keeps every cluster field when an unrelated field changes', async () => {
    const { putSpecs } = await openEditAndSave(headSpec());
    expect(screen.getByText(t.clusterMemberHidden)).toBeInTheDocument();
    expect(screen.getByText(t.clusterWarnGpuOverlap)).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText(t.runtimeSpecWorkDir), {
      target: { value: '/srv/models' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    const body = putSpecs[0].body;
    expect(body.work_dir).toBe('/srv/models');
    expect(body).toMatchObject({
      cluster_enabled: true,
      member_mode: 'automatic',
      cluster_network: 'lan',
      rpc_transport: 'direct',
      lan_exposure_ack: true,
      device_backend: 'cuda',
      cluster_members: [visibleMember, hiddenMember],
    });
    // The read-only cluster view never travels back.
    expect(body).not.toHaveProperty('cluster_warnings');
    expect(body).not.toHaveProperty('cluster_network_default');
    expect(body).not.toHaveProperty('cluster_vram_total_mb');
  });

  const formingStatus = {
    state: 'forming' as const,
    phase: 'members_ready' as const,
    members: [
      { position: 0, state: 'ready' as const },
      { position: 1, state: 'starting' as const },
    ],
  };

  it('shows the cluster progress in the editor header and keeps it out of the PUT', async () => {
    const { putSpecs } = await openEditAndSave(headSpec({ cluster_status: formingStatus }));
    const progress = screen.getByTestId('cluster-progress');
    expect(within(progress).getByText(t.clusterPhaseMembersReady)).toBeInTheDocument();
    expect(within(progress).getByText(`Beta: ${t.clusterMemberStateReady}`)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).not.toHaveProperty('cluster_status');
  });

  it('resets a member usage and shows the head the gateway answers', async () => {
    const answer = headSpec({
      cluster_vram_total_mb: 9000,
      cluster_members: [
        {
          ...visibleMember,
          ram_measured_mb: 0,
          gpus: [{ vendor: '', index: 1, vram_estimate_mb: 8000, vram_measured_mb: 0 }],
        },
        hiddenMember,
      ],
    });
    const reset = vi.fn(async () => answer);
    const view = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: headSpec() },
      resetClusterMemberUsage: reset,
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    expect(screen.getByTestId('cluster-totals')).toHaveTextContent('VRAM ≥ 16000 MB');

    fireEvent.click(screen.getByRole('button', { name: `${t.clusterMemberResetUsage}: Beta` }));
    fireEvent.click(screen.getByRole('button', { name: t.clusterMemberResetUsageConfirm }));

    // The member is named by its stored position too (#434).
    await waitFor(() => expect(reset).toHaveBeenCalledWith('map_1', 'srv_b', 0));
    await waitFor(() =>
      expect(screen.getByTestId('cluster-totals')).toHaveTextContent('VRAM ≥ 9000 MB'),
    );
    expect(screen.queryByText(`${t.clusterMemberMeasured} 900 MB`)).not.toBeInTheDocument();
    expect(view.putSpecs).toHaveLength(0);
  });

  it('resets a member by its stored position', async () => {
    const atOne = { ...visibleMember, position: 1 };
    const spec = headSpec({ cluster_members: [{ ...hiddenMember, position: 0 }, atOne] });
    const reset = vi.fn(async () => spec);
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
      resetClusterMemberUsage: reset,
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: `${t.clusterMemberResetUsage}: Beta` }));
    fireEvent.click(screen.getByRole('button', { name: t.clusterMemberResetUsageConfirm }));
    await waitFor(() => expect(reset).toHaveBeenCalledWith('map_1', 'srv_b', 1));
  });

  it('shows the compact cluster status in the live-status cell', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: headSpec({ cluster_status: formingStatus }) },
      statusRows: [makeStatus({ spec_id: 'spec_head' })],
    });
    const cell = await screen.findByTestId('cluster-progress-compact');
    expect(within(cell).getByText(t.clusterPhaseMembersReady)).toBeInTheDocument();
  });

  it('re-reads a head spec when its live state changes', async () => {
    const { fakeApi, storedSpecs, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: headSpec({ cluster_status: formingStatus }) },
      statusRows: [makeStatus({ spec_id: 'spec_head', state: 'starting' })],
    });
    const cell = await screen.findByTestId('cluster-progress-compact');
    expect(within(cell).getByText(t.clusterPhaseMembersReady)).toBeInTheDocument();
    const readsBefore = fakeApi.runtimeSpec.mock.calls.length;

    storedSpecs.map_1 = headSpec({
      cluster_status: {
        state: 'cooling_down',
        members: [
          { position: 0, state: 'ready' },
          { position: 1, state: 'failed' },
        ],
      },
    });
    stream.push([makeStatus({ spec_id: 'spec_head', state: 'failed' })]);

    await waitFor(() =>
      expect(
        within(screen.getByTestId('cluster-progress-compact')).getByText(t.clusterStateCoolingDown),
      ).toBeInTheDocument(),
    );
    expect(fakeApi.runtimeSpec.mock.calls).toHaveLength(readsBefore + 1);
  });

  it('does not re-read a head spec for a frame that changes no state', async () => {
    const { fakeApi, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: headSpec({ cluster_status: formingStatus }) },
      statusRows: [makeStatus({ spec_id: 'spec_head', state: 'starting' })],
    });
    await screen.findByTestId('cluster-progress-compact');
    const readsBefore = fakeApi.runtimeSpec.mock.calls.length;
    stream.push([makeStatus({ spec_id: 'spec_head', state: 'starting', in_flight: 2 })]);
    await act(async () => {});
    expect(fakeApi.runtimeSpec.mock.calls).toHaveLength(readsBefore);
  });

  it('re-reads a head spec when the list is shown again', async () => {
    const { storedSpecs } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: headSpec({ cluster_status: formingStatus }) },
      statusRows: [makeStatus({ spec_id: 'spec_head', state: 'starting' })],
    });
    await screen.findByTestId('cluster-progress-compact');
    await openStatusTab();
    storedSpecs.map_1 = headSpec({
      cluster_status: { state: 'formed', phase: 'formed', members: [] },
    });
    fireEvent.click(screen.getByRole('tab', { name: t.runtimeSpecs }));
    await waitFor(() =>
      expect(
        within(screen.getByTestId('cluster-progress-compact')).getByText(t.clusterPhaseFormed),
      ).toBeInTheDocument(),
    );
  });

  it('re-reads the head specs on an interval while the list is shown', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      // Not forming: the normal cadence (a forming head is re-read faster).
      const coolingDown = {
        state: 'cooling_down' as const,
        members: [{ position: 0, state: 'failed' as const }],
      };
      const { fakeApi, storedSpecs } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: headSpec({ cluster_status: coolingDown }) },
        statusRows: [makeStatus({ spec_id: 'spec_head', state: 'starting' })],
      });
      await screen.findByTestId('cluster-progress-compact');
      storedSpecs.map_1 = headSpec({
        cluster_status: { state: 'formed', phase: 'formed', members: [] },
      });
      const readsBefore = fakeApi.runtimeSpec.mock.calls.length;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(CLUSTER_SPEC_REFRESH_MS);
      });
      expect(fakeApi.runtimeSpec.mock.calls).toHaveLength(readsBefore + 1);
      await waitFor(() =>
        expect(
          within(screen.getByTestId('cluster-progress-compact')).getByText(t.clusterPhaseFormed),
        ).toBeInTheDocument(),
      );
    } finally {
      vi.useRealTimers();
    }
  });

  it('shows the cluster progress on the head row of the Live-Status tab', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: headSpec({ cluster_status: formingStatus }) },
      statusRows: [makeStatus({ spec_id: 'spec_head', state: 'starting', pid: 4200 })],
    });
    await openStatusTab();
    const progress = await within(screen.getByRole('table')).findByTestId(
      'cluster-progress-compact',
    );
    expect(within(progress).getByText(t.clusterPhaseMembersReady)).toBeInTheDocument();
    expect(within(progress).getByText(`Beta: ${t.clusterMemberStateReady}`)).toBeInTheDocument();
    // A member the caller may not see is named by its position only.
    expect(
      within(progress).getByText(
        `${t.clusterStatusMemberHidden(2)}: ${t.clusterMemberStateStarting}`,
      ),
    ).toBeInTheDocument();
  });

  it('re-reads a forming head fast on the Live-Status tab, and slows down once formed', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const { fakeApi, storedSpecs } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: headSpec({ cluster_status: formingStatus }) },
        statusRows: [makeStatus({ spec_id: 'spec_head', state: 'starting' })],
      });
      await openStatusTab();
      await screen.findByTestId('cluster-progress-compact');
      await act(async () => {
        await vi.advanceTimersByTimeAsync(100);
      });
      const reads = () => fakeApi.runtimeSpec.mock.calls.length;
      const before = reads();
      await act(async () => {
        await vi.advanceTimersByTimeAsync(CLUSTER_START_REFRESH_MS);
      });
      expect(reads()).toBe(before + 1);

      storedSpecs.map_1 = headSpec({
        cluster_status: { state: 'formed', phase: 'formed', members: [] },
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(CLUSTER_START_REFRESH_MS);
      });
      expect(
        within(screen.getByTestId('cluster-progress-compact')).getByText(t.clusterStateFormed),
      ).toBeInTheDocument();
      const formedAt = reads();
      await act(async () => {
        await vi.advanceTimersByTimeAsync(CLUSTER_START_REFRESH_MS * 3);
      });
      expect(reads()).toBe(formedAt);
    } finally {
      vi.useRealTimers();
    }
  });

  it('keeps one read per head in flight however fast the head is re-read', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const { fakeApi } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        specsByMappingId: { map_1: headSpec({ cluster_status: formingStatus }) },
        statusRows: [makeStatus({ spec_id: 'spec_head', state: 'starting' })],
      });
      await openStatusTab();
      await screen.findByTestId('cluster-progress-compact');
      await act(async () => {
        await vi.advanceTimersByTimeAsync(100);
      });
      fakeApi.runtimeSpec.mockImplementation(() => new Promise<RuntimeSpec>(() => {}));
      const before = fakeApi.runtimeSpec.mock.calls.length;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(CLUSTER_START_REFRESH_MS * 4);
      });
      expect(fakeApi.runtimeSpec.mock.calls).toHaveLength(before + 1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('drops the cluster status from an override click body', async () => {
    const { putSpecs, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: headSpec({ cluster_status: formingStatus }) },
      statusRows: [makeStatus({ spec_id: 'spec_head' })],
    });
    stream.setStatus('open');
    await openStatusTab();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimePinRunning }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).not.toHaveProperty('cluster_status');
  });

  it('keeps the cluster on an override click', async () => {
    const spec = headSpec({ cluster_vram_total_complete: false, cluster_ram_total_complete: true });
    const { putSpecs, stream } = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: { map_1: spec },
      statusRows: [makeStatus({ spec_id: 'spec_head' })],
    });
    stream.setStatus('open');
    await openStatusTab();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimePinRunning }));

    await waitFor(() => expect(putSpecs).toHaveLength(1));
    const body = putSpecs[0].body;
    expect(body).toMatchObject({
      admin_state: 'force_running',
      cluster_enabled: true,
      lan_exposure_ack: true,
      cluster_members: spec.cluster_members,
    });
    expect(body).not.toHaveProperty('cluster_warnings');
    expect(body).not.toHaveProperty('cluster_transport_default');
    expect(body).not.toHaveProperty('cluster_totals_complete');
    expect(body).not.toHaveProperty('cluster_vram_total_complete');
    expect(body).not.toHaveProperty('cluster_ram_total_complete');
  });

  it('sends a spec that is no head as cluster off', async () => {
    const { putSpecs } = await openEditAndSave(
      makeSpec({ configured: true, mapping_id: 'map_1', binary: '/usr/bin/llama-server' }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body).toMatchObject({
      cluster_enabled: false,
      member_mode: 'automatic',
      cluster_members: [],
      device_backend: 'auto',
    });
  });

  it('refuses a head save the gateway would refuse, before the round trip', async () => {
    const { putSpecs } = await openEditAndSave(headSpec());
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '-m\n/m.gguf' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(await screen.findByText(t.errorClusterRpcPlaceholderMissing)).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });

  it('refuses the cluster placeholders on a spec that is no head', async () => {
    const { putSpecs } = await openEditAndSave(
      makeSpec({ configured: true, mapping_id: 'map_1', binary: '/usr/bin/llama-server' }),
    );
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: { value: '--rpc\n${RPC_SERVERS}' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(await screen.findByText(t.errorClusterRpcPlaceholderWithoutCluster)).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });

  it('refuses a head binary switch while a member is hidden, before the round trip', async () => {
    const { putSpecs } = await openEditAndSave(headSpec());
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/opt/llama-b2/llama-server' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(await screen.findByText(t.errorClusterHeadBinaryLocked)).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });

  it('shows the cluster section for an Auto type that resolves to llama.cpp', async () => {
    await openEditAndSave(
      makeSpec({
        configured: true,
        mapping_id: 'map_1',
        type: '',
        effective_type: 'llama_cpp',
        binary: '/usr/bin/llama-server',
      }),
    );
    expect(screen.getByRole('checkbox', { name: t.clusterEnabledLabel })).toBeInTheDocument();
  });

  it('hides the cluster section for a spec that is no llama.cpp head', async () => {
    await openEditAndSave(
      makeSpec({
        configured: true,
        mapping_id: 'map_1',
        type: '',
        effective_type: 'vllm',
        binary: '/usr/bin/vllm',
      }),
    );
    expect(screen.queryByRole('checkbox', { name: t.clusterEnabledLabel })).not.toBeInTheDocument();
  });

  it('accepts the device placeholders as plain placeholders', async () => {
    const { putSpecs } = await openEditAndSave(headSpec());
    fireEvent.change(screen.getByLabelText(t.runtimeSpecArgs), {
      target: {
        value:
          '--rpc\n${RPC_SERVERS}\n--device\n${RPC_DEVICES},${DEVICES}\n-mmdev\n${FIRST_LOCAL_DEVICE}\n--alias\n${CUDA_FIRST_DEVICE}',
      },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
  });
});

describe('RuntimeAdminSection process_tree control (#424)', () => {
  const processTreeSelect = () => screen.getByRole('combobox', { name: t.runtimeSpecProcessTree });

  async function openEdit(spec: Partial<RuntimeSpec>, report?: RuntimeReport) {
    const binaryLabel =
      spec.execution_mode === 'wsl' ? t.runtimeSpecBinaryLinux : t.runtimeSpecBinary;
    const rendered = renderSection({
      mappings: [makeMapping({ id: 'map_1' })],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          id: 'spec_1',
          mapping_id: 'map_1',
          binary: '/usr/bin/llama-server',
          ...spec,
        }),
      },
      ...(report ? { report } : {}),
    });
    await screen.findByText('gw-model');
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(binaryLabel);
    return rendered;
  }

  it('shows the Windows-only control for a native spec, defaulting to direct', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
    expect(processTreeSelect().textContent).toContain(t.runtimeSpecProcessTreeDirect);
    expect(screen.getByText(t.runtimeSpecProcessTreeHint)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.process_tree).toBe('direct');
  });

  it('is hidden for a wsl spec and sends direct', async () => {
    const { putSpecs } = await openEdit({
      execution_mode: 'wsl',
      wsl_distro: 'Ubuntu-24.04',
      process_tree: 'direct',
    });
    expect(screen.queryByRole('combobox', { name: t.runtimeSpecProcessTree })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.process_tree).toBe('direct');
  });

  it('loads a stored job value and sends it unchanged on save', async () => {
    const { putSpecs } = await openEdit({ process_tree: 'job' });
    expect(processTreeSelect().textContent).toContain(t.runtimeSpecProcessTreeJob);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.process_tree).toBe('job');
  });

  it('treats a missing stored value as direct', async () => {
    const { putSpecs } = await openEdit({ process_tree: undefined });
    expect(processTreeSelect().textContent).toContain(t.runtimeSpecProcessTreeDirect);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.process_tree).toBe('direct');
  });

  it('the strata template on a new spec selects job', async () => {
    const { putSpecs } = renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-new' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: 'C:\\strata.cmd' },
    });
    await pickFlavorFormType(t.runtimeSpecTypeStrata);
    expect(processTreeSelect().textContent).toContain(t.runtimeSpecProcessTreeJob);
    addStrataCardAndRunConfig();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.process_tree).toBe('job');
  });

  it('the strata template pre-fills the engine log file when the list is empty', async () => {
    renderSection({
      report: makeReport({
        agent_version: '0.26.0',
        agent_features: ['runtime_manager', 'runtime_log_files'],
      }),
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    await pickFlavorFormType(t.runtimeSpecTypeStrata);
    expect(screen.getByLabelText(t.runtimeSpecLogFileName)).toHaveValue('engine');
    expect(screen.getByLabelText(t.runtimeSpecLogFilePath)).toHaveValue('${CONFIG_DIR}/engine.log');
  });

  it('the strata template declares no engine log when the agent lacks runtime_log_files', async () => {
    renderSection({
      report: makeReport({ agent_version: '0.25.2', agent_features: ['runtime_manager'] }),
    });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    await pickFlavorFormType(t.runtimeSpecTypeStrata);
    expect(screen.queryByLabelText(t.runtimeSpecLogFileName)).not.toBeInTheDocument();
  });

  it('labels the process_tree_agent_unknown warning', async () => {
    renderSection({ warnings: ['process_tree_agent_unknown'] });
    expect(await screen.findByText(t.runtimeProcessTreeAgentUnknownWarning)).toBeInTheDocument();
    expect(screen.queryByText('process_tree_agent_unknown')).not.toBeInTheDocument();
  });

  it('labels the process_tree_agent_unsupported warning', async () => {
    renderSection({ warnings: ['process_tree_agent_unsupported'] });
    expect(
      await screen.findByText(t.runtimeProcessTreeAgentUnsupportedWarning),
    ).toBeInTheDocument();
    expect(screen.queryByText('process_tree_agent_unsupported')).not.toBeInTheDocument();
  });

  describe('${HOST_GPU_IDS_MAIN_LAST} agent warning', () => {
    const oldAgent = () =>
      makeReport({ agent_version: '0.20.0', agent_features: ['runtime_manager'] });
    const newAgent = () =>
      makeReport({
        agent_version: '0.21.0',
        agent_features: ['runtime_manager', 'runtime_gpu_main_last'],
      });
    const settle = async () => {
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 0));
      });
    };

    it('warns when args use the placeholder and the agent lacks runtime_gpu_main_last', async () => {
      await openEdit({ args: ['--gpu', '${HOST_GPU_IDS_MAIN_LAST}'] }, oldAgent());
      expect(
        await screen.findByText(t.runtimeSpecAgentNoGpuMainLast, { exact: false }),
      ).toHaveTextContent('0.20.0');
    });

    it('warns for the placeholder in env or a config file too', async () => {
      await openEdit({ env: { GPUS: '${HOST_GPU_IDS_MAIN_LAST}' } }, oldAgent());
      expect(
        await screen.findByText(t.runtimeSpecAgentNoGpuMainLast, { exact: false }),
      ).toBeInTheDocument();
      cleanup();
      await openEdit(
        { config_files: [{ name: 'a.json', content: '{"g":"${HOST_GPU_IDS_MAIN_LAST}"}' }] },
        oldAgent(),
      );
      expect(
        await screen.findByText(t.runtimeSpecAgentNoGpuMainLast, { exact: false }),
      ).toBeInTheDocument();
    });

    it('stays quiet when the agent declares it, or the placeholder is unused', async () => {
      await openEdit({ args: ['--gpu', '${HOST_GPU_IDS_MAIN_LAST}'] }, newAgent());
      await settle();
      expect(
        screen.queryByText(t.runtimeSpecAgentNoGpuMainLast, { exact: false }),
      ).not.toBeInTheDocument();
      cleanup();
      await openEdit({ args: ['serve'] }, oldAgent());
      await settle();
      expect(
        screen.queryByText(t.runtimeSpecAgentNoGpuMainLast, { exact: false }),
      ).not.toBeInTheDocument();
    });
  });
});

describe('RuntimeAdminSection strata run-config import', () => {
  // The engine-log rewrite needs an agent that declares runtime_log_files
  // (0.26.0): an older one writes ${CONFIG_DIR} natively into the JSON.
  const logFilesAgent = () =>
    makeReport({
      agent_version: '0.26.0',
      agent_features: ['runtime_manager', 'runtime_log_files'],
    });
  async function openImport(report: RuntimeReport = logFilesAgent()) {
    const view = renderSection({ report });
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    await pickFlavorFormType(t.runtimeSpecTypeStrata);
    fireEvent.click(screen.getByRole('button', { name: t.strataImportOpen }));
    return view;
  }

  it('offers the import only for strata', async () => {
    renderSection();
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    expect(screen.queryByRole('button', { name: t.strataImportOpen })).not.toBeInTheDocument();
    await pickFlavorFormType(t.runtimeSpecTypeStrata);
    expect(screen.getByRole('button', { name: t.strataImportOpen })).toBeInTheDocument();
  });

  it('fills strata.json, the GPU rows 2,0,1, the timeout and the model name', async () => {
    await openImport();
    fireEvent.change(screen.getByLabelText(t.strataImportLabel), {
      target: { value: strataFixtureText },
    });
    fireEvent.click(screen.getByRole('button', { name: t.strataImportApply }));
    expect(screen.getByLabelText(t.runtimeSpecConfigFileName)).toHaveValue('strata.json');
    const content = screen.getByLabelText(t.runtimeSpecConfigFileContent) as HTMLTextAreaElement;
    expect(JSON.parse(content.value).model_name).toBe('${MODEL}');
    const indexes = [0, 1, 2].map(
      (i) =>
        (
          screen.getByLabelText(`${t.runtimeSpecGpuIndex}`, {
            selector: `#runtime-spec-gpu-index-${i}`,
          }) as HTMLInputElement
        ).value,
    );
    expect(indexes).toEqual(['2', '0', '1']);
    expect(screen.getByLabelText(t.runtimeSpecStartupTimeout)).toHaveValue(1905);
    expect(screen.getByLabelText(t.mappingAppName)).toHaveValue('qwen3.8-flash-next-unsloth-q8_0');
  });

  it('fills the log-files list with the engine log and rewrites log in the file', async () => {
    await openImport();
    fireEvent.change(screen.getByLabelText(t.strataImportLabel), {
      target: { value: strataFixtureText },
    });
    fireEvent.click(screen.getByRole('button', { name: t.strataImportApply }));
    expect(screen.getByLabelText(t.runtimeSpecLogFileName)).toHaveValue('engine');
    expect(screen.getByLabelText(t.runtimeSpecLogFilePath)).toHaveValue('${CONFIG_DIR}/engine.log');
    const content = screen.getByLabelText(t.runtimeSpecConfigFileContent) as HTMLTextAreaElement;
    expect(JSON.parse(content.value).log).toBe('${CONFIG_DIR}/engine.log');
  });

  it('replaces engine* log rows on a second import and keeps the others', async () => {
    await openImport();
    const base = JSON.parse(strataFixtureText) as Record<string, unknown>;
    const importText = (o: Record<string, unknown>) => {
      fireEvent.change(screen.getByLabelText(t.strataImportLabel), {
        target: { value: JSON.stringify(o) },
      });
      fireEvent.click(screen.getByRole('button', { name: t.strataImportApply }));
    };
    const names = () =>
      (screen.getAllByLabelText(t.runtimeSpecLogFileName) as HTMLInputElement[]).map(
        (n) => n.value,
      );
    importText({ ...base, replicas: 2 });
    expect(names()).toEqual(['engine-r0', 'engine-r1']);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecLogFileAdd }));
    const all = screen.getAllByLabelText(t.runtimeSpecLogFileName);
    fireEvent.change(all[2], { target: { value: 'access' } });
    fireEvent.click(screen.getByRole('button', { name: t.strataImportOpen }));
    importText({ ...base });
    expect(names()).toEqual(['access', 'engine']);
  });

  it('keeps a log row merely starting with "engine" on a re-import', async () => {
    await openImport();
    fireEvent.change(screen.getByLabelText(t.strataImportLabel), {
      target: { value: strataFixtureText },
    });
    fireEvent.click(screen.getByRole('button', { name: t.strataImportApply }));
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecLogFileAdd }));
    fireEvent.change(screen.getAllByLabelText(t.runtimeSpecLogFileName)[1], {
      target: { value: 'engineering' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.strataImportOpen }));
    fireEvent.change(screen.getByLabelText(t.strataImportLabel), {
      target: { value: strataFixtureText },
    });
    fireEvent.click(screen.getByRole('button', { name: t.strataImportApply }));
    expect(
      (screen.getAllByLabelText(t.runtimeSpecLogFileName) as HTMLInputElement[]).map(
        (n) => n.value,
      ),
    ).toEqual(['engineering', 'engine']);
  });

  it('keeps log as is, declares no engine log and says why when the agent lacks runtime_log_files', async () => {
    await openImport(makeReport({ agent_version: '0.25.2', agent_features: ['runtime_manager'] }));
    fireEvent.change(screen.getByLabelText(t.strataImportLabel), {
      target: { value: strataFixtureText },
    });
    fireEvent.click(screen.getByRole('button', { name: t.strataImportApply }));
    const content = screen.getByLabelText(t.runtimeSpecConfigFileContent) as HTMLTextAreaElement;
    expect(JSON.parse(content.value).log).toBe(
      (JSON.parse(strataFixtureText) as Record<string, unknown>).log,
    );
    expect(content.value).not.toContain('${CONFIG_DIR}');
    expect(screen.queryByLabelText(t.runtimeSpecLogFileName)).not.toBeInTheDocument();
    expect(screen.getByText(t.strataImportWarnEngineLogNeedsAgent)).toBeInTheDocument();
  });

  it('warns when more than four replicas were capped', async () => {
    await openImport();
    const base = JSON.parse(strataFixtureText) as Record<string, unknown>;
    fireEvent.change(screen.getByLabelText(t.strataImportLabel), {
      target: { value: JSON.stringify({ ...base, replicas: 6 }) },
    });
    fireEvent.click(screen.getByRole('button', { name: t.strataImportApply }));
    expect(screen.getByText(t.strataImportWarnLogFilesCapped)).toBeInTheDocument();
    expect(screen.getAllByLabelText(t.runtimeSpecLogFileName)).toHaveLength(4);
  });

  it('shows an inline error and writes nothing for a bad paste', async () => {
    await openImport();
    fireEvent.change(screen.getByLabelText(t.strataImportLabel), { target: { value: '{nope' } });
    fireEvent.click(screen.getByRole('button', { name: t.strataImportApply }));
    expect(screen.getByText(t.strataImportErrorInvalidJson)).toBeInTheDocument();
    expect(screen.queryByLabelText(t.runtimeSpecConfigFileName)).not.toBeInTheDocument();
  });
});

// #430: a spec's declared log files reach the live log as a second row of tabs,
// and a failed generation's file tails reach the last-error tooltip.
describe('RuntimeAdminSection declared log files', () => {
  function renderWithLogFiles(report?: RuntimeReport, lastError?: RuntimeStatus['last_error']) {
    const handles = renderSection({
      mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'Alpha' })],
      specsByMappingId: {
        map_1: fullSpec({
          log_files: [
            { name: 'engine', path: '${CONFIG_DIR}/engine.log' },
            { name: 'access', path: '/var/log/model/access.log' },
          ],
        }),
      },
      statusRows: [makeStatus({ spec_id: 'spec_1', model: 'app-model', last_error: lastError })],
      ...(report ? { report } : {}),
    });
    handles.stream.setStatus('open');
    return handles;
  }

  it("passes the spec's declared log files to the log view, in order", async () => {
    renderWithLogFiles(
      makeReport({ agent_version: '0.26.0', agent_features: ['runtime_log_files'] }),
    );
    await openStatusTab();
    await screen.findByText('Alpha');
    fireEvent.click(inRowWith('Alpha').getByRole('button', { name: t.runtimeLogs }));

    const dialog = await screen.findByRole('dialog');
    const sources = within(dialog).getByRole('tablist', { name: t.runtimeLogsSourceLabel });
    expect(
      within(sources)
        .getAllByRole('tab')
        .map((tab) => tab.textContent),
    ).toEqual([t.runtimeLogsSourceProcess, 'engine', 'access']);
    fireEvent.click(within(dialog).getByRole('tab', { name: 'engine' }));
    expect(within(dialog).queryByText(t.runtimeLogsFileUnsupported)).not.toBeInTheDocument();
  });

  it('tells the log view when the agent lacks runtime_log_files', async () => {
    renderWithLogFiles(makeReport({ agent_version: '0.25.2', agent_features: ['runtime_logs'] }));
    await openStatusTab();
    await screen.findByText('Alpha');
    fireEvent.click(inRowWith('Alpha').getByRole('button', { name: t.runtimeLogs }));

    const dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('tab', { name: 'engine' }));
    expect(within(dialog).getByText(t.runtimeLogsFileUnsupported)).toBeInTheDocument();
  });

  it('renders one section per log file tail under the stderr tail, as text', async () => {
    renderWithLogFiles(undefined, {
      message: 'exited with code 1',
      at: '2026-11-27T10:00:00Z',
      exit_code: 1,
      failures: 1,
      stderr_tail: 'stderr says bye',
      log_file_tails: [
        { name: 'engine', tail: 'engine: <b>fatal</b> error' },
        { name: 'access', tail: 'GET /health 500' },
      ],
    });
    await openStatusTab();

    fireEvent.mouseOver(await screen.findByText('exited with code 1'));
    const tooltip = await screen.findByRole('tooltip');
    expect(
      within(tooltip).getByText(`${t.runtimeLastErrorLogFile('engine')}:`),
    ).toBeInTheDocument();
    expect(
      within(tooltip).getByText(`${t.runtimeLastErrorLogFile('access')}:`),
    ).toBeInTheDocument();
    // Text, never HTML.
    expect(within(tooltip).getByText('engine: <b>fatal</b> error')).toBeInTheDocument();
    expect(tooltip.querySelector('b')).toBeNull();
    expect(within(tooltip).getByText('GET /health 500')).toBeInTheDocument();
    // Below the stderr tail, in the order the agent sent them.
    const text = tooltip.textContent ?? '';
    expect(text.indexOf('stderr says bye')).toBeLessThan(text.indexOf('engine: <b>fatal</b>'));
    expect(text.indexOf('engine: <b>fatal</b>')).toBeLessThan(text.indexOf('GET /health 500'));
  });

  // A file-mode agent's specs exist only in its report; its declared log files
  // reach the view from there, narrowed defensively (the config is unknown).
  it("takes a file-mode spec's log files from the agent's report", async () => {
    const { stream } = renderSection({
      report: fileModeReport(
        {
          specs: [
            {
              id: 'spec_1',
              model: 'app-model',
              log_files: [
                { name: 'engine', path: '${CONFIG_DIR}/engine.log' },
                { name: 'Process', path: '/var/log/p.log' },
                { name: 'ENGINE', path: '/var/log/dup.log' },
                { name: 'bad/name', path: '/var/log/bad.log' },
                { path: '/var/log/nameless.log' },
                'not-a-record',
                { name: 'a', path: '/var/log/a.log' },
                { name: 'b', path: '/var/log/b.log' },
                { name: 'c', path: '/var/log/c.log' },
                { name: 'd', path: '/var/log/d.log' },
              ],
            },
          ],
        },
        {},
        { agent_version: '0.26.0', agent_features: ['runtime_manager', 'runtime_log_files'] },
      ),
      statusRows: [makeStatus({ spec_id: 'spec_1', model: 'app-model' })],
    });
    stream.setStatus('open');
    await openStatusTab();
    await screen.findByText('app-model');
    fireEvent.click(inRowWith('app-model').getByRole('button', { name: t.runtimeLogs }));

    const dialog = await screen.findByRole('dialog');
    const sources = within(dialog).getByRole('tablist', { name: t.runtimeLogsSourceLabel });
    expect(
      within(sources)
        .getAllByRole('tab')
        .map((tab) => tab.textContent),
    ).toEqual([t.runtimeLogsSourceProcess, 'engine', 'a', 'b', 'c']);
  });

  it('shows no source row for a file-mode spec without log files', async () => {
    const { stream } = renderSection({
      report: fileModeReport({ specs: [{ id: 'spec_1', model: 'app-model' }] }),
      statusRows: [makeStatus({ spec_id: 'spec_1', model: 'app-model' })],
    });
    stream.setStatus('open');
    await openStatusTab();
    await screen.findByText('app-model');
    fireEvent.click(inRowWith('app-model').getByRole('button', { name: t.runtimeLogs }));

    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).queryAllByRole('tablist')).toHaveLength(0);
  });
});

// ---------------------------------------------------------------------------
// #434: mixed NVIDIA + AMD hosts. GPU indexes restart per vendor, so a card is
// (vendor, index): the pickers, the budgets, the drift check and the live VRAM
// all key on that pair, and the device backend says what auto resolves to.
// ---------------------------------------------------------------------------

describe('RuntimeAdminSection mixed-vendor GPUs', () => {
  const mixedHardware = () =>
    makeHardware([
      {
        index: 0,
        vendor: 'nvidia',
        name: 'NVIDIA GeForce RTX 4090',
        uuid: 'GPU-nv0',
        memory_total_bytes: 24 * 1024 * 1024 * 1024,
      },
      {
        index: 0,
        vendor: 'amd',
        name: 'AMD Radeon RX 6800',
        uuid: 'GPU-amd0',
        memory_total_bytes: 16 * 1024 * 1024 * 1024,
      },
    ]);

  async function openCreateForm() {
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecCreate }));
    fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app' } });
    fireEvent.change(screen.getByLabelText(t.runtimeSpecBinary), {
      target: { value: '/usr/bin/llama-server' },
    });
  }

  async function pickGpu(rowIdx: number, name: RegExp) {
    fireEvent.mouseDown(screen.getAllByRole('combobox', { name: t.runtimeSpecGpuPick })[rowIdx]);
    fireEvent.click(await screen.findByRole('option', { name }));
  }

  it('lists NVIDIA 0 and AMD 0 as distinct choices and saves the vendor', async () => {
    const { putSpecs } = renderSection({ hardware: mixedHardware() });
    await openCreateForm();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));

    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.runtimeSpecGpuPick }));
    const labels = (await screen.findAllByRole('option')).map((o) => o.textContent ?? '');
    expect(labels).toContain('NVIDIA 0 · NVIDIA GeForce RTX 4090 · nv0');
    expect(labels).toContain('AMD 0 · AMD Radeon RX 6800 · amd0');
    fireEvent.click(screen.getByRole('option', { name: /^AMD 0 · AMD Radeon RX 6800/ }));

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.gpus).toEqual([
      { vendor: 'amd', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 },
    ]);
  });

  it('keeps the same index of two vendors apart: neither a duplicate nor offered twice', async () => {
    const { putSpecs } = renderSection({ hardware: mixedHardware() });
    await openCreateForm();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
    await pickGpu(0, /^NVIDIA 0/);
    // Row 1 is offered only the card row 0 does not hold.
    fireEvent.mouseDown(screen.getAllByRole('combobox', { name: t.runtimeSpecGpuPick })[1]);
    const labels = (await screen.findAllByRole('option')).map((o) => o.textContent ?? '');
    expect(labels.some((l) => l.startsWith('NVIDIA 0'))).toBe(false);
    fireEvent.click(screen.getByRole('option', { name: /^AMD 0/ }));

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(putSpecs[0].body.gpus.map((g) => [g.vendor, g.index])).toEqual([
      ['nvidia', 0],
      ['amd', 0],
    ]);
  });

  it('shows what auto resolves to and refuses a mismatch', async () => {
    const { putSpecs, created } = renderSection({ hardware: mixedHardware() });
    await openCreateForm();
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
    await pickGpu(0, /^NVIDIA 0/);
    expect(await screen.findByText(t.runtimeBackendResolvesTo('cuda'))).toBeInTheDocument();
    await pickGpu(1, /^AMD 0/);
    expect(await screen.findByText(t.runtimeBackendResolvesTo('vulkan'))).toBeInTheDocument();

    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.clusterDeviceBackend }));
    fireEvent.click(await screen.findByRole('option', { name: 'cuda' }));
    expect(await screen.findByText(t.runtimeBackendMismatchHint)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeBackendResolvesTo('vulkan'))).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecCreate }));
    await waitFor(() =>
      expect(screen.getAllByText(t.runtimeBackendMismatchHint).length).toBeGreaterThan(1),
    );
    expect(created).toHaveLength(0);
    expect(putSpecs).toHaveLength(0);
  });

  it('reads a legacy row as the server legacy vendor for the backend and the picker', async () => {
    renderSection({
      hardware: mixedHardware(),
      server: { gpu_legacy_vendor: 'nvidia' },
      mappings: [makeMapping()],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          binary: '/usr/bin/llama-server',
          gpus: [{ vendor: '', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 }],
        }),
      },
    });
    await waitForEnabledButton(t.runtimeSpecEditAction);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecEditAction }));
    expect(await screen.findByText(t.runtimeBackendResolvesTo('cuda'))).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: t.runtimeSpecGpuPick }).textContent).toMatch(
      /^NVIDIA 0 · /,
    );
  });

  it('shows the live VRAM of the card at the same vendor and index', async () => {
    renderSection({
      mappings: [makeMapping({ id: 'map_mixed', gateway_model_name: 'gw-map_mixed' })],
      specsByMappingId: {
        map_mixed: makeSpec({
          configured: true,
          mapping_id: 'map_mixed',
          id: 'spec_mixed',
          gpus: [{ vendor: 'amd', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 }],
        }),
      },
      statusRows: [
        makeStatus({
          spec_id: 'spec_mixed',
          gpus: [
            { vendor: 'nvidia', index: 0, vram_measured_mb: 5000 },
            { vendor: 'amd', index: 0, vram_measured_mb: 7000 },
          ],
        }),
      ],
    });
    await waitFor(() =>
      expect(cellForColumn('gw-map_mixed', t.runtimeSpecGpus)).toHaveTextContent(
        /^AMD 0: 7000 MB$/,
      ),
    );
  });

  it('prefills each budget row from a card and saves its vendor', async () => {
    const { putBudgets } = renderSection({ hardware: mixedHardware() });
    fireEvent.click(await screen.findByText(t.runtimeLimits));
    fireEvent.click(await screen.findByRole('button', { name: t.runtimeSpecGpuAdd }));
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));

    const pickers = await screen.findAllByRole('combobox', { name: t.runtimeSpecGpuPick });
    expect(pickers.map((p) => p.textContent)).toEqual([
      'NVIDIA 0 · NVIDIA GeForce RTX 4090 · nv0',
      'AMD 0 · AMD Radeon RX 6800 · amd0',
    ]);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putBudgets).toHaveLength(1));
    expect(putBudgets[0]).toEqual([
      { vendor: 'nvidia', index: 0, budget_mb: 24576, expected_uuid: '', expected_name: '' },
      { vendor: 'amd', index: 0, budget_mb: 16384, expected_uuid: '', expected_name: '' },
    ]);
  });

  it('compares the budget drift with the card at the same vendor and index', async () => {
    renderSection({
      hardware: mixedHardware(),
      gpuBudgets: [
        {
          vendor: 'amd',
          index: 0,
          budget_mb: 16000,
          expected_uuid: 'GPU-amd0',
          expected_name: 'AMD Radeon RX 6800',
        },
        {
          vendor: 'nvidia',
          index: 0,
          budget_mb: 24000,
          expected_uuid: 'GPU-old',
          expected_name: 'NVIDIA GeForce RTX 3090',
        },
      ],
    });
    fireEvent.click(await screen.findByText(t.runtimeLimits));
    expect(
      await screen.findByRole('button', { name: `${t.runtimeGpuDriftIconLabel}: NVIDIA 0` }),
    ).toBeInTheDocument();
    expect(
      screen.queryByRole('button', { name: `${t.runtimeGpuDriftIconLabel}: AMD 0` }),
    ).not.toBeInTheDocument();
  });

  it('shows and dismisses the legacy-mapping note, then has the server read again', async () => {
    const dismiss = vi.fn(async () => undefined);
    const refresh = vi.fn();
    renderSection({
      server: { gpu_vendor_note: true, gpu_legacy_vendor: 'nvidia' },
      dismissGpuVendorNote: dismiss,
      onServerRefresh: refresh,
    });
    expect(await screen.findByText(t.gpuLegacyMappedNote('NVIDIA'))).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.gpuLegacyMappedDismiss }));
    await waitFor(() => expect(dismiss).toHaveBeenCalledWith('srv_1'));
    await waitFor(() =>
      expect(screen.queryByText(t.gpuLegacyMappedNote('NVIDIA'))).not.toBeInTheDocument(),
    );
    // The server prop is the parent's cached row: without a fresh read the
    // note would come back with the next mount of this screen.
    expect(refresh).toHaveBeenCalledTimes(1);
  });

  it('does not have the server read again when the dismissal fails', async () => {
    const refresh = vi.fn();
    renderSection({
      server: { gpu_vendor_note: true, gpu_legacy_vendor: 'nvidia' },
      dismissGpuVendorNote: vi.fn(async () => Promise.reject(new Error('nope'))),
      onServerRefresh: refresh,
    });
    fireEvent.click(await screen.findByRole('button', { name: t.gpuLegacyMappedDismiss }));
    await waitFor(() =>
      expect(screen.getByRole('button', { name: t.gpuLegacyMappedDismiss })).toBeEnabled(),
    );
    expect(screen.getByText(t.gpuLegacyMappedNote('NVIDIA'))).toBeInTheDocument();
    expect(refresh).not.toHaveBeenCalled();
  });

  it('switches a budget row to another vendor card and drops its drift snapshot', async () => {
    const { putBudgets } = renderSection({
      hardware: mixedHardware(),
      gpuBudgets: [
        {
          vendor: 'nvidia',
          index: 0,
          budget_mb: 20000,
          expected_uuid: 'GPU-nv0',
          expected_name: 'NVIDIA GeForce RTX 4090',
        },
      ],
    });
    fireEvent.click(await screen.findByText(t.runtimeLimits));
    const picker = await screen.findByRole('combobox', { name: t.runtimeSpecGpuPick });
    expect(picker.textContent).toMatch(/^NVIDIA 0 · /);
    fireEvent.mouseDown(picker);
    fireEvent.click(await screen.findByRole('option', { name: /^AMD 0 · / }));
    expect(screen.getByRole('combobox', { name: t.runtimeSpecGpuPick }).textContent).toMatch(
      /^AMD 0 · /,
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putBudgets).toHaveLength(1));
    // The snapshot named the NVIDIA card; the gateway takes a new one for AMD 0.
    expect(putBudgets[0]).toEqual([
      { vendor: 'amd', index: 0, budget_mb: 20000, expected_uuid: '', expected_name: '' },
    ]);
  });

  // The backend refuses a backend that cannot drive one of the spec's GPUs
  // unless the save leaves the stored spec's device-plan inputs unchanged
  // (refusalUnlessUnchanged): the backend, the cards and whether the agent
  // injects the visibility variable. The form mirrors that exactly.
  describe('backend mismatch of a stored spec', () => {
    const storedMismatch = () =>
      makeSpec({
        configured: true,
        binary: '/usr/bin/llama-server',
        device_backend: 'cuda',
        gpus: [
          { vendor: 'nvidia', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 },
          { vendor: 'amd', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 },
        ],
      });

    async function openStored() {
      const view = renderSection({
        hardware: mixedHardware(),
        mappings: [makeMapping()],
        specsByMappingId: { map_1: storedMismatch() },
      });
      await waitForEnabledButton(t.runtimeSpecEditAction);
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecEditAction }));
      await screen.findByLabelText(t.runtimeSpecBinary);
      expect(screen.getByText(t.runtimeBackendMismatchHint)).toBeInTheDocument();
      return view;
    }

    it('re-sends the unchanged spec', async () => {
      const { putSpecs } = await openStored();
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(putSpecs).toHaveLength(1));
      expect(putSpecs[0].body.device_backend).toBe('cuda');
      expect(putSpecs[0].body.gpus.map((g) => [g.vendor, g.index])).toEqual([
        ['nvidia', 0],
        ['amd', 0],
      ]);
    });

    it('refuses the spec with a GPU removed', async () => {
      const { putSpecs } = await openStored();
      fireEvent.click(screen.getAllByRole('button', { name: t.runtimeSpecGpuRemove })[0]);
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() =>
        expect(screen.getAllByText(t.runtimeBackendMismatchHint).length).toBeGreaterThan(1),
      );
      expect(putSpecs).toHaveLength(0);
    });

    it('refuses the spec with a GPU added', async () => {
      const { putSpecs } = await openStored();
      fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecGpuAdd }));
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() =>
        expect(screen.getAllByText(t.runtimeBackendMismatchHint).length).toBeGreaterThan(1),
      );
      expect(putSpecs).toHaveLength(0);
    });

    it('refuses the spec once the agent would inject the visibility variable', async () => {
      const { putSpecs } = await openStored();
      fireEvent.click(screen.getByLabelText(t.runtimeSpecSetVisibleDevices));
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() =>
        expect(screen.getAllByText(t.runtimeBackendMismatchHint).length).toBeGreaterThan(1),
      );
      expect(putSpecs).toHaveLength(0);
    });
  });

  // The gateway reads a row without a vendor as the server's stored legacy
  // vendor alone. With none stored, such a row and a vendor-qualified one at
  // the same index are two keys there, so the form lets the save through
  // although the report's only vendor would read them as one card.
  it('checks duplicate cards with the stored legacy vendor only', async () => {
    const { putSpecs } = renderSection({
      hardware: makeHardware([
        {
          index: 0,
          vendor: 'nvidia',
          name: 'NVIDIA GeForce RTX 4090',
          uuid: 'GPU-nv0',
          memory_total_bytes: 24 * 1024 * 1024 * 1024,
        },
      ]),
      mappings: [makeMapping()],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          binary: '/usr/bin/llama-server',
          gpus: [
            { vendor: '', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 },
            { vendor: 'nvidia', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 },
          ],
        }),
      },
    });
    await waitForEnabledButton(t.runtimeSpecEditAction);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(putSpecs).toHaveLength(1));
    expect(screen.queryByText(new RegExp(t.runtimeGpuIndexDuplicate))).not.toBeInTheDocument();
  });

  it('refuses a vendorless row and the legacy vendor card at the same index', async () => {
    const { putSpecs } = renderSection({
      server: { gpu_legacy_vendor: 'nvidia' },
      mappings: [makeMapping()],
      specsByMappingId: {
        map_1: makeSpec({
          configured: true,
          binary: '/usr/bin/llama-server',
          gpus: [
            { vendor: '', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 },
            { vendor: 'nvidia', index: 0, vram_estimate_mb: 0, vram_measured_mb: 0 },
          ],
        }),
      },
    });
    await waitForEnabledButton(t.runtimeSpecEditAction);
    fireEvent.click(screen.getByRole('button', { name: t.runtimeSpecEditAction }));
    await screen.findByLabelText(t.runtimeSpecBinary);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(await screen.findByText(`${t.runtimeGpuIndexDuplicate}: NVIDIA 0`)).toBeInTheDocument();
    expect(putSpecs).toHaveLength(0);
  });

  it('shows no legacy-mapping note once it is acknowledged', async () => {
    renderSection({ server: { gpu_vendor_note: false, gpu_legacy_vendor: 'nvidia' } });
    await screen.findByRole('button', { name: t.runtimeSpecCreate });
    expect(screen.queryByText(t.gpuLegacyMappedNote('NVIDIA'))).not.toBeInTheDocument();
  });
});

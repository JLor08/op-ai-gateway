// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MappingSection } from './MappingSection';
import { ToastProvider } from './shared/ToastProvider';
import { messages, type Locale } from '../i18n';
import {
  PortalApiError,
  type BenchmarkStatus,
  type CreateMappingRequest,
  type PortalApplication,
  type PortalModelMapping,
  type PortalServer,
  type UpdateMappingRequest,
} from '../api';
import type { PortalApi } from './shared/types';

// The two capability controls are non-native MUI Selects (shared/SelectField):
// open by mouseDown on the combobox, then click the option in the portal.
// `fireEvent.change` has no value setter to drive here.
async function pickOption(comboLabel: string, optionLabel: string) {
  fireEvent.mouseDown(screen.getByRole('combobox', { name: comboLabel }));
  fireEvent.click(await screen.findByRole('option', { name: optionLabel }));
}

// One determined capability row, the shape the DTO's `capabilities` array
// carries -- what the form SEEDS from (never the folded boolean, which cannot
// express unknown).
function capRow(capability: string, verdict: 'yes' | 'no') {
  return { capability, verdict, source: 'manual', checked_at: '2026-07-16T12:00:00Z' };
}

const server: PortalServer = {
  id: 'srv_1',
  name: 'Server 1',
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
  type: 'vllm',
  port: 8000,
  scheme: 'https',
  endpoint: 'https://s1.example.test:8000',
  api_flavors: ['openai'],
  priority: 0,
  weight: 0,
  timeout_ms: 30000,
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
  loaded_models_path: '',
  loaded_models_format: '',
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

// Both locales, not just German (issue #89): run the whole suite once per locale
// so the component's English strings get the same real rendering assertions.
for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function renderSection(
    opts: {
      mappings?: PortalModelMapping[];
      application?: PortalApplication;
      // The server's applications, as the benchmark sub-view lists them; only
      // `application` owns `mappings`.
      applications?: PortalApplication[];
      benchmarkApplication?: PortalApi['benchmarkApplication'];
      benchmarkMapping?: PortalApi['benchmarkMapping'];
      benchmarkStatus?: PortalApi['benchmarkStatus'];
      subscribeBenchmark?: PortalApi['subscribeBenchmark'];
      mappingBenchmarks?: PortalApi['mappingBenchmarks'];
      activeBenchmarks?: PortalApi['activeBenchmarks'];
      probeMappingContext?: PortalApi['probeMappingContext'];
      // Replaces the fake backend's update, for a test of a refused save.
      updateMapping?: PortalApi['updateMapping'];
    } = {},
  ) {
    const mappings = opts.mappings ?? [];
    // The fake backend's own row state, so a SECOND save in one test starts from
    // what the FIRST one returned rather than from the original fixture.
    const mappingState = new Map(mappings.map((m) => [m.id, m]));
    const app = opts.application ?? application;
    const created: { serverId: string; body: CreateMappingRequest }[] = [];
    const updated: { id: string; body: UpdateMappingRequest }[] = [];
    const idle: BenchmarkStatus = {
      running: false,
      server_id: 's1',
      scope: 'application',
      total: 0,
      done: 0,
    };
    const fakeApi = {
      mappings: vi.fn(async (applicationId: string) => ({
        data: applicationId === app.id ? mappings : [],
      })),
      // The benchmark sub-view (BenchmarkSection) loads the server's apps on mount.
      applications: vi.fn(async () => ({ data: opts.applications ?? [app] })),
      createMapping: vi.fn(async (applicationId: string, body: CreateMappingRequest) => {
        created.push({ serverId: applicationId, body });
        return makeMapping({ id: 'map_created', ...(body as Partial<PortalModelMapping>) });
      }),
      updateMapping: vi.fn(async (id: string, body: UpdateMappingRequest) => {
        updated.push({ id, body });
        // Faithful enough about CAPABILITIES for the three states to be
        // observable, because that is the whole point of the round trip: ''
        // DELETES the row, 'yes'/'no' writes a `manual` one, and the response
        // carries POST-write truth -- which is what the re-opened form seeds
        // from. A fake that echoed the request back would hide exactly the
        // defect this design exists to prevent.
        const { capability_verdicts: verdicts = {}, ...fields } = body;
        const current = mappingState.get(id);
        const caps = [...(current?.capabilities ?? [])];
        for (const [capability, verdict] of Object.entries(verdicts)) {
          const at = caps.findIndex((c) => c.capability === capability);
          if (verdict === '') {
            if (at >= 0) caps.splice(at, 1);
            continue;
          }
          const row = capRow(capability, verdict);
          if (at >= 0) caps[at] = row;
          else caps.push(row);
        }
        const verdictOf = (capability: string) =>
          caps.some((c) => c.capability === capability && c.verdict === 'yes');
        const next = makeMapping({
          ...(current ?? {}),
          id,
          ...(fields as Partial<PortalModelMapping>),
          capabilities: caps,
          is_mtp: verdictOf('mtp'),
          vision_capable: verdictOf('vision'),
        });
        mappingState.set(id, next);
        return next;
      }),
      deleteMapping: vi.fn(async () => ({ ok: true })),
      syncApplicationModels: vi.fn(async () => ({
        added: 0,
        disabled: 0,
        unchanged: 0,
        conflicted: 0,
      })),
      benchmarkServer: vi.fn(async () => idle),
      benchmarkApplication: opts.benchmarkApplication ?? vi.fn(async () => idle),
      benchmarkMapping: opts.benchmarkMapping ?? vi.fn(async () => idle),
      benchmarkStatus: opts.benchmarkStatus ?? vi.fn(async () => idle),
      // Default no-op SSE subscription (returns an unsub) so the sub-view doesn't
      // call an undefined method; tests exercising a live frame override it.
      subscribeBenchmark: opts.subscribeBenchmark ?? vi.fn(() => () => {}),
      mappingBenchmarks: opts.mappingBenchmarks ?? vi.fn(async () => []),
      // The edit form polls the running benchmarks to gate the context-probe button.
      activeBenchmarks: opts.activeBenchmarks ?? vi.fn(async () => []),
      probeMappingContext: opts.probeMappingContext ?? vi.fn(async () => idle),
      probeMappingVram: vi.fn(async () => idle),
      ...(opts.updateMapping ? { updateMapping: opts.updateMapping } : {}),
    };

    render(
      <ToastProvider>
        {/* pollIntervalMs=0 drives the status poll immediately (no 2s wait). */}
        <MappingSection t={t} api={fakeApi} server={server} application={app} pollIntervalMs={0} />
      </ToastProvider>,
    );
    return { fakeApi, created, updated };
  }

  afterEach(cleanup);

  describe(`MappingSection performance metrics [${locale}]`, () => {
    it('sends all nine metric fields from the create form with distinct values', async () => {
      const { created } = renderSection();
      // Open the create sub-view from the list action.
      fireEvent.click(screen.getByRole('button', { name: t.mappingCreate }));

      fireEvent.change(screen.getByLabelText(t.mappingGatewayName), {
        target: { value: 'gw-model' },
      });
      fireEvent.change(screen.getByLabelText(t.mappingAppName), { target: { value: 'app-model' } });
      // Distinct values per field so a crossed wiring (e.g. promptTps → load_time_ms)
      // is caught rather than passing silently.
      fireEvent.change(screen.getByLabelText(t.mappingContextSize), {
        target: { value: '131072' },
      });
      fireEvent.change(screen.getByLabelText(t.mappingGenTokensPerSecond), {
        target: { value: '40.5' },
      });
      fireEvent.change(screen.getByLabelText(t.mappingPromptTokensPerSecond), {
        target: { value: '200.25' },
      });
      fireEvent.change(screen.getByLabelText(t.mappingLoadTimeMs), { target: { value: '1500' } });
      fireEvent.change(screen.getByLabelText(t.mappingMaxConcurrency), { target: { value: '16' } });
      fireEvent.change(screen.getByLabelText(t.mappingRecommendedConcurrency), {
        target: { value: '8' },
      });
      fireEvent.change(screen.getByLabelText(t.mappingGenTpsAtCapacity), {
        target: { value: '640.5' },
      });
      await pickOption(t.mappingIsMtp, t.mappingCapabilityYes);
      await pickOption(t.mappingVisionCapable, t.mappingCapabilityYes);
      fireEvent.click(screen.getByRole('checkbox', { name: t.mappingMetricsLocked }));

      // In the mask, the submit button carries the same "create" label.
      fireEvent.click(screen.getByRole('button', { name: t.mappingCreate }));

      await waitFor(() => expect(created).toHaveLength(1));
      expect(created[0].body).toMatchObject({
        gen_tokens_per_second: 40.5,
        prompt_tokens_per_second: 200.25,
        load_time_ms: 1500,
        context_size: 131072,
        // The two capability controls travel in the authoritative field, never
        // as the legacy booleans: those are plain bools on the create request,
        // so they can only ever say "yes" and an unset `false` is
        // indistinguishable from a control nobody looked at.
        capability_verdicts: { mtp: 'yes', vision: 'yes' },
        metrics_locked: true,
        max_concurrency: 16,
        recommended_concurrency: 8,
        gen_tokens_per_second_at_capacity: 640.5,
      });
      expect(created[0].body).not.toHaveProperty('is_mtp');
      expect(created[0].body).not.toHaveProperty('vision_capable');
    });

    it('populates every metric field on edit and OMITS the unchanged ones on resubmit', async () => {
      const { updated } = renderSection({
        mappings: [
          makeMapping({
            id: 'map_1',
            context_size: 8192,
            gen_tokens_per_second: 40.5,
            prompt_tokens_per_second: 200.25,
            load_time_ms: 1500,
            is_mtp: true,
            vision_capable: true,
            // The ROWS, not just the folded booleans: the two capability
            // controls seed from these, so a fixture carrying `is_mtp: true`
            // with no row would (correctly) render UNKNOWN.
            capabilities: [capRow('mtp', 'yes'), capRow('vision', 'yes')],
            metrics_locked: true,
            max_concurrency: 16,
            recommended_concurrency: 8,
            gen_tokens_per_second_at_capacity: 640.5,
          }),
        ],
      });
      await screen.findByText('gw-model');
      fireEvent.click(screen.getByRole('button', { name: t.mappingEdit }));

      // Each input must reflect its OWN row value (catches an openEdit transposition).
      expect((screen.getByLabelText(t.mappingContextSize) as HTMLInputElement).value).toBe('8192');
      expect((screen.getByLabelText(t.mappingGenTokensPerSecond) as HTMLInputElement).value).toBe(
        '40.5',
      );
      expect(
        (screen.getByLabelText(t.mappingPromptTokensPerSecond) as HTMLInputElement).value,
      ).toBe('200.25');
      expect((screen.getByLabelText(t.mappingLoadTimeMs) as HTMLInputElement).value).toBe('1500');
      expect((screen.getByLabelText(t.mappingMaxConcurrency) as HTMLInputElement).value).toBe('16');
      expect(
        (screen.getByLabelText(t.mappingRecommendedConcurrency) as HTMLInputElement).value,
      ).toBe('8');
      expect((screen.getByLabelText(t.mappingGenTpsAtCapacity) as HTMLInputElement).value).toBe(
        '640.5',
      );
      expect(screen.getByRole('combobox', { name: t.mappingIsMtp }).textContent).toBe(
        t.mappingCapabilityYes,
      );
      expect(screen.getByRole('combobox', { name: t.mappingVisionCapable }).textContent).toBe(
        t.mappingCapabilityYes,
      );
      expect(
        (screen.getByRole('checkbox', { name: t.mappingMetricsLocked }) as HTMLInputElement)
          .checked,
      ).toBe(true);

      fireEvent.click(screen.getByRole('button', { name: t.mappingSave }));

      await waitFor(() => expect(updated).toHaveLength(1));
      expect(updated[0].id).toBe('map_1');
      // Since issue #65 an UNCHANGED metric is omitted, exactly like the
      // capability controls and for the same reason: these columns are
      // machine-owned (probes, benchmarks, the EWMA writers), so re-stating a
      // value this form merely READ would revert a metric a background probe
      // wrote while the form was open. The operator-owned policy flag is still
      // always sent.
      expect(updated[0].body).toMatchObject({ metrics_locked: true });
      for (const key of [
        'context_size',
        'gen_tokens_per_second',
        'prompt_tokens_per_second',
        'load_time_ms',
        'energy_wh_per_token',
        'max_concurrency',
        'recommended_concurrency',
        'gen_tokens_per_second_at_capacity',
      ]) {
        expect(updated[0].body).not.toHaveProperty(key);
      }
      // Capabilities were already omitted when unchanged; still are.
      expect(updated[0].body).not.toHaveProperty('capability_verdicts');
      expect(updated[0].body).not.toHaveProperty('is_mtp');
      expect(updated[0].body).not.toHaveProperty('vision_capable');
    });
  });

  // #340: the gateway refuses an audio metric edit it cannot store -- a
  // count without a limit, a negative value -- with the text metrics' code,
  // mapping.metric_invalid, which the toast names in the operator's language
  // rather than the server's English.
  describe(`MappingSection audio metrics [${locale}]`, () => {
    it('names a refused audio metrics edit by its localized label', async () => {
      const updateMapping = vi.fn(async () => {
        throw new PortalApiError(400, 'mapping.metric_invalid', 'raw server text');
      }) as unknown as PortalApi['updateMapping'];
      renderSection({ mappings: [makeMapping({ id: 'map_1' })], updateMapping });
      await screen.findByText('gw-model');
      fireEvent.click(screen.getByRole('button', { name: t.mappingEdit }));
      fireEvent.change(screen.getByLabelText(t.mappingAudioRateX), { target: { value: '2' } });
      fireEvent.click(screen.getByRole('button', { name: t.mappingSave }));

      await waitFor(() =>
        expect(updateMapping).toHaveBeenCalledWith(
          'map_1',
          expect.objectContaining({ audio_rate_x: 2 }),
        ),
      );
      expect(
        await screen.findByText(`mapping.metric_invalid: ${t.errorMappingMetricInvalid}`),
      ).toBeInTheDocument();
      expect(screen.queryByText(/raw server text/)).not.toBeInTheDocument();
    });
  });

  describe(`MappingSection capability verdicts [${locale}]`, () => {
    it('is not undone by the next unrelated save', async () => {
      // The defect the whole design shape exists to prevent, end to end through
      // the screen that owns the save. `MappingForm` seeds ONCE and never
      // re-syncs from props, so the link that has to hold is: the reset's
      // response carries post-delete truth, `submitEdit` stores it, and the
      // re-opened form seeds from THAT. Break any link and the operator's next
      // edit -- a context-size fix -- silently re-establishes a permanent
      // `manual` verdict with an ordinary 200 and nothing on screen.
      const { updated } = renderSection({
        mappings: [
          makeMapping({
            id: 'map_1',
            context_size: 4096,
            is_mtp: true,
            vision_capable: true,
            capabilities: [capRow('vision', 'yes')],
          }),
        ],
      });
      await screen.findByText('gw-model');

      // SAVE 1: hand `vision` back to detection.
      fireEvent.click(screen.getByRole('button', { name: t.mappingEdit }));
      await pickOption(t.mappingVisionCapable, t.mappingCapabilityUnknown);
      fireEvent.click(screen.getByRole('button', { name: t.mappingSave }));
      await waitFor(() => expect(updated).toHaveLength(1));
      expect(updated[0].body.capability_verdicts).toEqual({ vision: '' });

      // SAVE 2: re-open the SAME mapping and change only the context size. The
      // control must have re-seeded to unknown, so no capability entry may be
      // sent at all -- if it re-seeded to the pre-reset "yes", this body would
      // carry `{vision: 'yes'}` and mint the permanent row all over again.
      await waitFor(() =>
        expect(screen.getByRole('button', { name: t.mappingEdit })).toBeEnabled(),
      );
      fireEvent.click(screen.getByRole('button', { name: t.mappingEdit }));
      expect(screen.getByRole('combobox', { name: t.mappingVisionCapable }).textContent).toBe(
        t.mappingCapabilityUnknown,
      );
      fireEvent.change(screen.getByLabelText(t.mappingContextSize), {
        target: { value: '262144' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.mappingSave }));

      await waitFor(() => expect(updated).toHaveLength(2));
      expect(updated[1].body.context_size).toBe(262144);
      expect(updated[1].body).not.toHaveProperty('capability_verdicts');
      expect(updated[1].body).not.toHaveProperty('vision_capable');
    });
  });

  describe(`MappingSection status field [${locale}]`, () => {
    it('keeps the status control on the ordinary form and sends the chosen value', async () => {
      const { updated } = renderSection({
        mappings: [makeMapping({ id: 'map_1', status: 'active' })],
      });
      await screen.findByText('gw-model');
      fireEvent.click(screen.getByRole('button', { name: t.mappingEdit }));

      // The pin the agent-runtime tab's own tests cannot stand in for. `MappingForm`
      // is shared, and the launch-spec form beside that tab deliberately dropped its
      // status control (the mapping owns the field; the tab one to the left edits
      // it) -- which gives a later "nothing needs status on a form any more"
      // cleanup a plausible wrong target. Gate the select behind the tab's own flag
      // and every test on that tab still passes, while an ORDINARY application --
      // which has no runtime spec and no second tab -- silently loses the only way
      // to take one of its models out of service from the portal.
      const select = screen.getByRole('combobox', { name: t.tableStatus });
      // A non-native MUI Select (shared/SelectField): open it, then click the
      // option. `fireEvent.change` has no value setter to drive here.
      fireEvent.mouseDown(select);
      fireEvent.click(await screen.findByRole('option', { name: t.statusDisabled }));
      fireEvent.click(screen.getByRole('button', { name: t.mappingSave }));

      await waitFor(() => expect(updated).toHaveLength(1));
      expect(updated[0].id).toBe('map_1');
      expect(updated[0].body.status).toBe('disabled');
    });
  });

  describe(`MappingSection reasoning levels [${locale}]`, () => {
    it("gates the reasoning field on the application's type", async () => {
      // vllm carries levels: the field shows and a change is sent.
      const { updated } = renderSection({ mappings: [makeMapping({ id: 'map_1' })] });
      await screen.findByText('gw-model');
      fireEvent.click(screen.getByRole('button', { name: t.mappingEdit }));
      await pickOption(t.mappingReasoning, t.mappingReasoningModeNone);
      fireEvent.click(screen.getByRole('button', { name: t.mappingSave }));
      await waitFor(() => expect(updated).toHaveLength(1));
      expect(updated[0].body.reasoning).toEqual({ mode: 'none' });
      cleanup();

      // ollama does not: no field.
      renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        application: { ...application, type: 'ollama' },
      });
      await screen.findByText('gw-model');
      fireEvent.click(screen.getByRole('button', { name: t.mappingEdit }));
      expect(screen.queryByRole('combobox', { name: t.mappingReasoning })).toBeNull();
    });
  });

  describe(`MappingSection vision column [${locale}]`, () => {
    it('renders the Vision column value per row (visible by default)', async () => {
      renderSection({
        mappings: [
          makeMapping({ id: 'map_1', gateway_model_name: 'gw-vision', vision_capable: true }),
          makeMapping({ id: 'map_2', gateway_model_name: 'gw-text', vision_capable: false }),
        ],
      });
      await screen.findByText('gw-vision');
      await screen.findByText('gw-text');

      // Not defaultHidden, so it shows without opening the column menu. "Vision"
      // is both the column header label and the true-row cell's chip label, so at
      // least two matches (header + chip) are expected. The false row shows an
      // en-dash (U+2013) — the unified false glyph, not the old em-dash "—".
      expect(screen.getAllByText('Vision').length).toBeGreaterThanOrEqual(2);
      expect(screen.getAllByText('–').length).toBeGreaterThan(0);
    });
  });

  describe(`MappingSection benchmark navigation [${locale}]`, { timeout: 15_000 }, () => {
    it('opens the benchmark area scoped to the mapping from the row action (no immediate run)', async () => {
      const { fakeApi } = renderSection({
        mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-model' })],
      });
      await screen.findByText('gw-model');

      // Two "Benchmark" buttons share the label: the panel header (visible text →
      // application scope) and the inline row icon button (no text → mapping scope).
      const rowButton = screen
        .getAllByRole('button', { name: t.runBenchmark })
        .find((b) => b.textContent === '');
      expect(rowButton).toBeTruthy();
      fireEvent.click(rowButton!);

      // It navigates to the consolidated area (never starts a run) — the section
      // heading + breadcrumb crumb render, and no trigger endpoint was called.
      expect(
        await screen.findByRole('heading', { level: 2, name: new RegExp(t.benchmarkArea) }),
      ).toBeInTheDocument();
      expect(fakeApi.benchmarkMapping).not.toHaveBeenCalled();
      expect(fakeApi.benchmarkApplication).not.toHaveBeenCalled();
      expect(fakeApi.benchmarkServer).not.toHaveBeenCalled();
    });

    // The server's first application is not necessarily this one. The row
    // action names the mapping's own application, so the benchmark area reads
    // the mapping's images-only marker from that application's mappings.
    it("scopes the benchmark area to the mapping's own application, not the server's first", async () => {
      renderSection({
        mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-model', images_only: true })],
        applications: [
          { ...application, id: 'app_0', endpoint: 'https://s0.example.test:8000' },
          application,
        ],
      });
      await screen.findByText('gw-model');
      const rowButton = screen
        .getAllByRole('button', { name: t.runBenchmark })
        .find((b) => b.textContent === '');
      fireEvent.click(rowButton!);

      const start = await screen.findByRole('button', { name: t.benchmarkStart });
      await waitFor(() => expect(start).toBeDisabled());
      expect(start).toHaveAccessibleDescription(t.benchmarkImagesOnlyHint);
    });

    it('opens the benchmark area scoped to the application from the panel action (no immediate run)', async () => {
      const { fakeApi } = renderSection({
        mappings: [makeMapping({ id: 'map_1', gateway_model_name: 'gw-model' })],
      });
      await screen.findByText('gw-model');

      // The panel header "Benchmark" button carries visible text (the icon-only row
      // action does not), so getByText targets the header (application-scoped) entry.
      fireEvent.click(screen.getByText(t.runBenchmark));

      expect(
        await screen.findByRole('heading', { level: 2, name: new RegExp(t.benchmarkArea) }),
      ).toBeInTheDocument();
      expect(fakeApi.benchmarkApplication).not.toHaveBeenCalled();
      expect(fakeApi.benchmarkMapping).not.toHaveBeenCalled();
      expect(fakeApi.benchmarkServer).not.toHaveBeenCalled();
    });
  });

  describe(`MappingSection manual context-size probe [${locale}]`, () => {
    const appWithProbe: PortalApplication = { ...application, context_probe_path: '/props' };

    it('probes the context size and fills the field (without auto-saving)', async () => {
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

      const { updated } = renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        application: appWithProbe,
        probeMappingContext,
        benchmarkStatus,
      });
      await screen.findByText('gw-model');
      fireEvent.click(screen.getByRole('button', { name: t.mappingEdit }));

      const probeBtn = await screen.findByRole('button', { name: t.mappingProbeContext });
      expect(probeBtn).not.toBeDisabled();
      fireEvent.click(probeBtn);

      await waitFor(() => expect(probeMappingContext).toHaveBeenCalledWith('map_1'));
      // The status poll's reported size fills the context field — fill only.
      await waitFor(() =>
        expect((screen.getByLabelText(t.mappingContextSize) as HTMLInputElement).value).toBe(
          '8192',
        ),
      );
      // Filling the field must NOT trigger a save; the user still saves manually.
      expect(updated).toHaveLength(0);
    });

    it('disables the probe button when the app has no context_probe_path', async () => {
      renderSection({ mappings: [makeMapping({ id: 'map_1' })] }); // module app: context_probe_path === ""
      await screen.findByText('gw-model');
      fireEvent.click(screen.getByRole('button', { name: t.mappingEdit }));

      const probeBtn = await screen.findByRole('button', { name: t.mappingProbeContext });
      expect(probeBtn).toBeDisabled();
    });

    it('disables the probe button while this server has an active run', async () => {
      const activeBenchmarks = vi.fn(async () => [
        { running: true, server_id: 'srv_1', scope: 'server', total: 2, done: 1 },
      ]) as unknown as PortalApi['activeBenchmarks'];
      renderSection({
        mappings: [makeMapping({ id: 'map_1' })],
        application: appWithProbe,
        activeBenchmarks,
      });
      await screen.findByText('gw-model');
      fireEvent.click(screen.getByRole('button', { name: t.mappingEdit }));

      const probeBtn = await screen.findByRole('button', { name: t.mappingProbeContext });
      await waitFor(() => expect(probeBtn).toBeDisabled());
    });
  });

  describe(`MappingSection optional metric columns [${locale}]`, () => {
    it('exposes the Ladezeit and Prompt-throughput columns (hidden by default) via the column menu', async () => {
      renderSection({
        mappings: [makeMapping({ load_time_ms: 1500, prompt_tokens_per_second: 40.5 })],
      });
      await screen.findByText('gw-model'); // list loaded
      // Both metric columns are hidden by default.
      expect(screen.queryByText('1500')).toBeNull();
      expect(screen.queryByText('40.5')).toBeNull();

      // Open the column-settings menu once and enable both optional metric columns.
      // (The menu is a modal that stays open across checkbox toggles; getByText below
      // ignores the aria-hidden background, so the values are found while it's open.)
      fireEvent.click(screen.getByRole('button', { name: t.listColumns }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.mappingLoadTimeMs }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.mappingPromptTokensPerSecond }));
      expect(screen.getByText('1500')).toBeInTheDocument();
      // Throughput is shown to two decimals (see the formatting test below).
      expect(screen.getByText('40.50')).toBeInTheDocument();
    });

    it('shows throughput to two decimals and energy to ten', async () => {
      renderSection({
        mappings: [
          makeMapping({
            gen_tokens_per_second: 12.3456,
            gen_tokens_per_second_at_capacity: 8.019,
            energy_wh_per_token: 0.0000001234,
          }),
        ],
      });
      await screen.findByText('gw-model');

      fireEvent.click(screen.getByRole('button', { name: t.listColumns }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.mappingGenTokensPerSecond }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.mappingGenTpsAtCapacity }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.mappingEnergyWhPerToken }));

      expect(screen.getByText('12.35')).toBeInTheDocument();
      expect(screen.getByText('8.02')).toBeInTheDocument();
      // Energy per token is a very small number; ten decimals keep it readable.
      expect(screen.getByText('0.0000001234')).toBeInTheDocument();
    });

    it('sorts the numeric metric columns by magnitude, not lexically', async () => {
      // 9 vs 100 is the pair that exposes text sorting: '100' precedes '9'.
      renderSection({
        mappings: [
          makeMapping({ id: 'm1', gateway_model_name: 'gw-hundred', gen_tokens_per_second: 100 }),
          makeMapping({ id: 'm2', gateway_model_name: 'gw-nine', gen_tokens_per_second: 9 }),
          makeMapping({ id: 'm3', gateway_model_name: 'gw-twenty', gen_tokens_per_second: 20 }),
        ],
      });
      await screen.findByText('gw-hundred');

      fireEvent.click(screen.getByRole('button', { name: t.listColumns }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.mappingGenTokensPerSecond }));
      fireEvent.keyDown(screen.getByRole('checkbox', { name: t.mappingGenTokensPerSecond }), {
        key: 'Escape',
      });

      fireEvent.click(await screen.findByRole('button', { name: t.mappingGenTokensPerSecond }));

      await waitFor(() => {
        const shown = screen
          .getAllByRole('row')
          .slice(1)
          .map((row) => row.querySelector('td')?.textContent ?? '');
        expect(shown).toEqual(['gw-nine', 'gw-twenty', 'gw-hundred']);
      });
    });
  });
}

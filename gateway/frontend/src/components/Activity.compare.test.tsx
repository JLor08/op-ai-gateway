// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Activity } from './Activity';
import { DEFAULT_COLUMN_ORDER } from './activityColumns';
import { ToastProvider } from './shared/ToastProvider';
import { PreferencesProvider } from './shared/preferences';
import { messages, type Locale } from '../i18n';
import {
  PortalApiError,
  type ActivityQuery,
  type CompareModel,
  type UsageEvent,
  type UsageGroupRow,
  type UsagePage,
} from '../api';
import type { PortalApi } from './shared/types';

const histogram = { bins: [], min: 0, max: 0, bin_size: 0, p50: 0, p95: 0, p99: 0 };

function makeRow(overrides: Partial<UsageEvent> = {}): UsageEvent {
  return {
    id: 'req_1',
    user_id: 'usr_1',
    token_id: 'tok_1',
    api_flavor: 'portal_chat',
    model: 'qwen-coder',
    provider: 'mock',
    host: 'mock-host',
    input_tokens: 2,
    output_tokens: 6,
    total_tokens: 8,
    latency_ms: 14,
    status: 'success',
    created_at: '2026-07-10T12:01:00Z',
    cached_tokens: 0,
    cache_write_tokens: 0,
    prompt_per_second: 12.5,
    tokens_per_second: 40,
    http_status: 200,
    content_type: 'application/json',
    req_path: '/v1/chat/completions',
    provider_model: 'qwen2.5',
    stream: true,
    token_name: 'Dev Token',
    server_name: 'GPU 1',
    ...overrides,
  } as UsageEvent;
}

function makePage(rows: UsageEvent[]): UsagePage {
  return { data: rows, page: 1, limit: 25, total: rows.length, total_pages: 1 };
}

function makeGroup(overrides: Partial<UsageGroupRow> = {}): UsageGroupRow {
  return {
    key: 'srv-a',
    key_label: 'GPU A',
    count: 3,
    error_count: 0,
    non_token_requests: 0,
    input_tokens: 10,
    output_tokens: 20,
    total_tokens: 30,
    cached_tokens: 0,
    cache_write_tokens: 0,
    energy_wh: 1,
    cost_eur: 0.1,
    first_at: '2026-07-10T12:00:00Z',
    last_at: '2026-07-10T12:30:00Z',
    ...overrides,
  };
}

const MODELS: CompareModel[] = [
  {
    id: 'claude-sonnet-4',
    has_cache_read: true,
    has_cache_write: true,
    input_per_mtok: 3,
    output_per_mtok: 15,
    cache_read_per_mtok: 0.3,
    cache_write_per_mtok: 3.75,
  },
  {
    id: 'gpt-4o',
    has_cache_read: true,
    has_cache_write: false,
    input_per_mtok: 2.5,
    output_per_mtok: 10,
    cache_read_per_mtok: 1.25,
    cache_write_per_mtok: 2.5,
  },
];

type Over = {
  activity?: PortalApi['activity'];
  usageGroups?: PortalApi['usageGroups'];
  getCurrency?: PortalApi['getCurrency'];
  compareModels?: PortalApi['compareModels'];
  prefs?: Record<string, unknown>;
};

function makeApi(over: Over = {}) {
  return {
    activity: over.activity ?? vi.fn(async () => makePage([makeRow()])),
    activityStats: vi.fn(async () => ({
      totals: {
        total_requests: 1,
        error_count: 0,
        cached_tokens: 0,
        cache_write_tokens: 0,
        input_tokens: 2,
        output_tokens: 6,
      },
      prompt_per_second: histogram,
      tokens_per_second: histogram,
    })),
    subscribeActivity: vi.fn(() => vi.fn()),
    activeRequests: vi.fn(async () => ({ data: [] })),
    usageTimeSeries: vi.fn(async () => ({ points: [], bucket_seconds: 5, from: '', to: '' })),
    usageGroups:
      over.usageGroups ?? vi.fn(async () => ({ data: [makeGroup()], group_by: 'server' })),
    tokens: vi.fn(async () => ({ data: [] })),
    adminUsers: vi.fn(async () => ({ data: [] })),
    userTokens: vi.fn(async () => ({ data: [] })),
    getCurrency: over.getCurrency ?? vi.fn(async () => ({ usd_per_eur: 0 })),
    compareModels: over.compareModels ?? vi.fn(async () => ({ data: MODELS })),
    preferences: vi.fn(async () => over.prefs ?? {}),
    setPreference: vi.fn(async () => ({ ok: true })),
    captureDetail: vi.fn(),
    deleteCapture: vi.fn(),
    setCaptureSecret: vi.fn(),
  };
}

function lastQuery(fn: unknown): ActivityQuery {
  const calls = (fn as { mock: { calls: ActivityQuery[][] } }).mock.calls;
  return calls[calls.length - 1][0];
}

// usePreference mirrors every key into localStorage; start each test without it.
beforeEach(() => window.localStorage.clear());
afterEach(cleanup);

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function renderActivity(over: Over = {}) {
    const api = makeApi(over);
    render(
      <PreferencesProvider api={api as unknown as PortalApi}>
        <ToastProvider>
          <Activity t={t} api={api as unknown as PortalApi} role="user" onUnauthorized={vi.fn()} />
        </ToastProvider>
      </PreferencesProvider>,
    );
    return api;
  }

  describe(`Activity compare cost [${locale}]`, () => {
    it('has the de and en strings', () => {
      expect(t.compareModelLabel).toBeTruthy();
      expect(t.compareModelOff).toBeTruthy();
      expect(t.activityColCompareCostModel('m')).toContain('(m)');
      expect(t.compareCostPriceNote).toBeTruthy();
      expect(t.compareCostEstimatedNote).toBeTruthy();
    });

    it('shows no compare column and sends no compare_model while off', async () => {
      const api = renderActivity();
      await screen.findByRole('cell', { name: 'qwen-coder' });
      expect(
        screen.queryByRole('columnheader', { name: new RegExp(`^${t.activityColCompareCost}`) }),
      ).not.toBeInTheDocument();
      expect(lastQuery(api.activity).compare_model).toBeUndefined();
    });

    it('lists the models, picks one and refetches with it', async () => {
      const api = renderActivity({
        activity: vi.fn(async () =>
          makePage([makeRow({ compare_cost_usd: 0.5, compare_cost_estimated: false })]),
        ),
      });
      await screen.findByRole('cell', { name: 'qwen-coder' });
      await waitFor(() => expect(api.compareModels).toHaveBeenCalled());
      const box = screen.getByRole('combobox', { name: t.compareModelLabel });
      fireEvent.mouseDown(box);
      expect(await screen.findByRole('option', { name: t.compareModelOff })).toBeInTheDocument();
      expect(screen.getByRole('option', { name: 'gpt-4o' })).toBeInTheDocument();
      fireEvent.click(screen.getByRole('option', { name: 'claude-sonnet-4' }));
      await waitFor(() => expect(lastQuery(api.activity).compare_model).toBe('claude-sonnet-4'));
      expect(
        await screen.findByRole('columnheader', {
          name: t.activityColCompareCostModel('claude-sonnet-4'),
        }),
      ).toBeInTheDocument();
      expect(lastQuery(api.activityStats).compare_model).toBe('claude-sonnet-4');
      // Persisted as the preference.
      await waitFor(() =>
        expect(api.setPreference).toHaveBeenCalledWith('activity.compareModel', 'claude-sonnet-4'),
      );
    });

    it('turns it off again with the Off option', async () => {
      const api = renderActivity({ prefs: { 'activity.compareModel': 'gpt-4o' } });
      const header = t.activityColCompareCostModel('gpt-4o');
      expect(await screen.findByRole('columnheader', { name: header })).toBeInTheDocument();
      fireEvent.mouseDown(screen.getByRole('combobox', { name: t.compareModelLabel }));
      fireEvent.click(await screen.findByRole('option', { name: t.compareModelOff }));
      await waitFor(() =>
        expect(screen.queryByRole('columnheader', { name: header })).not.toBeInTheDocument(),
      );
      expect(lastQuery(api.activity).compare_model).toBeUndefined();
    });

    it('renders values, a ≈ prefix for estimates and an em dash for none', async () => {
      const activity = vi.fn(async () =>
        makePage([
          makeRow({ id: 'a', compare_cost_usd: 0.5, compare_cost_estimated: false }),
          makeRow({ id: 'b', compare_cost_usd: 0.25, compare_cost_estimated: true }),
          makeRow({ id: 'c' }),
          makeRow({ id: 'd', compare_cost_usd: null }),
        ]),
      );
      renderActivity({ activity, prefs: { 'activity.compareModel': 'gpt-4o' } });
      // No factor: USD, shown as-is.
      expect(await screen.findByText('$ 0.5000')).toBeInTheDocument();
      expect(screen.getByText('≈ $ 0.2500')).toBeInTheDocument();
      // Rows c and d have no compare value; the cost column is hidden by default.
      const dashes = screen.getAllByText('—');
      expect(dashes.length).toBeGreaterThanOrEqual(2);
    });

    it('converts the USD value to the cost unit with the EUR factor', async () => {
      const activity = vi.fn(async () =>
        makePage([makeRow({ compare_cost_usd: 0.5, compare_cost_estimated: true })]),
      );
      renderActivity({
        activity,
        getCurrency: vi.fn(async () => ({ usd_per_eur: 2 })),
        prefs: { 'activity.compareModel': 'gpt-4o' },
      });
      // 0.5 USD / 2 = 0.25 EUR = 25 ct (the default unit).
      expect(await screen.findByText('≈ 25.0000 ct')).toBeInTheDocument();
    });

    it('explains a cell with the model, its prices and the estimate note', async () => {
      const activity = vi.fn(async () =>
        makePage([makeRow({ compare_cost_usd: 0.5, compare_cost_estimated: true })]),
      );
      renderActivity({ activity, prefs: { 'activity.compareModel': 'claude-sonnet-4' } });
      const cell = await screen.findByText('≈ $ 0.5000');
      fireEvent.mouseOver(cell);
      const tip = await screen.findByRole('tooltip');
      expect(tip).toHaveTextContent('claude-sonnet-4');
      expect(tip).toHaveTextContent(`${t.compareCostInput}: $ 3.00`);
      expect(tip).toHaveTextContent(`${t.compareCostOutput}: $ 15.00`);
      expect(tip).toHaveTextContent(`${t.compareCostCacheRead}: $ 0.30`);
      expect(tip).toHaveTextContent(`${t.compareCostCacheWrite}: $ 3.75`);
      expect(tip).toHaveTextContent(t.compareCostPriceNote);
      expect(tip).toHaveTextContent(t.compareCostEstimatedNote);
    });

    it('shows the column per group and in an expanded group member row', async () => {
      const usageGroups = vi.fn(async () => ({
        data: [makeGroup({ compare_cost_usd: 1.5, compare_cost_estimated: true })],
        group_by: 'server',
      }));
      const activity = vi.fn(async () =>
        makePage([makeRow({ id: 'm1', compare_cost_usd: 0.75, compare_cost_estimated: false })]),
      );
      const api = renderActivity({
        usageGroups,
        activity,
        prefs: { 'activity.compareModel': 'gpt-4o', 'activity.groupByChain': ['server'] },
      });
      const header = t.activityColCompareCostModel('gpt-4o');
      expect(await screen.findByRole('columnheader', { name: header })).toBeInTheDocument();
      expect(await screen.findByText('≈ $ 1.5000')).toBeInTheDocument();
      await waitFor(() => expect(lastQuery(usageGroups).compare_model).toBe('gpt-4o'));
      fireEvent.click(screen.getByRole('button', { name: 'GPU A' }));
      expect(await screen.findByText('$ 0.7500')).toBeInTheDocument();
      expect(screen.getAllByRole('columnheader', { name: header })).toHaveLength(2);
      expect(lastQuery(api.activity).compare_model).toBe('gpt-4o');
    });

    it('puts the column right after the cost column for a saved order that predates it', async () => {
      const saved = DEFAULT_COLUMN_ORDER.filter((id) => id !== 'compare_cost');
      renderActivity({
        activity: vi.fn(async () => makePage([makeRow({ compare_cost_usd: 0.5 })])),
        prefs: {
          'activity.compareModel': 'gpt-4o',
          'table.activity.order': saved,
          'table.activity.hidden': [],
        },
      });
      const header = t.activityColCompareCostModel('gpt-4o');
      await screen.findByRole('columnheader', { name: header });
      const texts = screen.getAllByRole('columnheader').map((h) => h.textContent ?? '');
      const cost = texts.findIndex((x) => x.startsWith(t.activityColCostEur));
      expect(cost).toBeGreaterThan(-1);
      expect(texts[cost + 1].startsWith(header)).toBe(true);
    });

    it('does the same in the group view for a saved group order', async () => {
      renderActivity({
        usageGroups: vi.fn(async () => ({
          data: [makeGroup({ compare_cost_usd: 1 })],
          group_by: 'server',
        })),
        prefs: {
          'activity.compareModel': 'gpt-4o',
          'activity.groupByChain': ['server'],
          'activity.groups.order': [
            'count',
            'error_count',
            'non_token_requests',
            'total_tokens',
            'input_tokens',
            'cached_tokens',
            'cache_write_tokens',
            'output_tokens',
            'energy_wh',
            'cost_eur',
            'span',
          ],
        },
      });
      const header = t.activityColCompareCostModel('gpt-4o');
      await screen.findByRole('columnheader', { name: header });
      const texts = screen.getAllByRole('columnheader').map((h) => h.textContent ?? '');
      const cost = texts.findIndex((x) => x === t.activityColCostEur);
      expect(cost).toBeGreaterThan(-1);
      expect(texts[cost + 1]).toBe(header);
    });

    it('falls back to off when a stored model is not in the loaded list', async () => {
      const api = renderActivity({ prefs: { 'activity.compareModel': 'retired-model' } });
      await waitFor(() => expect(api.compareModels).toHaveBeenCalled());
      await waitFor(() => expect(lastQuery(api.activity).compare_model).toBeUndefined());
      expect(
        screen.queryByRole('columnheader', {
          name: t.activityColCompareCostModel('retired-model'),
        }),
      ).not.toBeInTheDocument();
      await waitFor(() =>
        expect(api.setPreference).toHaveBeenCalledWith('activity.compareModel', ''),
      );
    });

    it('falls back to off when the backend calls the model unknown', async () => {
      const asked: (string | undefined)[] = [];
      const activity = vi.fn(async (q?: ActivityQuery) => {
        asked.push(q?.compare_model);
        if (q?.compare_model) {
          throw new PortalApiError(400, 'usage.compare_model_unknown', 'unknown compare model');
        }
        return makePage([makeRow()]);
      });
      const api = renderActivity({ activity, prefs: { 'activity.compareModel': 'gpt-4o' } });
      // The stored model is tried (and refused), then the list is refetched without it.
      await waitFor(() => expect(asked).toContain('gpt-4o'));
      await waitFor(() => expect(lastQuery(api.activity).compare_model).toBeUndefined());
      expect(asked.indexOf('gpt-4o')).toBeLessThan(asked.length - 1);
      expect(await screen.findByRole('cell', { name: 'qwen-coder' })).toBeInTheDocument();
      expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });

    it('falls back to off when the groups endpoint calls the model unknown', async () => {
      const asked: (string | undefined)[] = [];
      const usageGroups = vi.fn(async (q?: ActivityQuery & { group_by?: string }) => {
        asked.push(q?.compare_model);
        if (q?.compare_model) {
          throw new PortalApiError(400, 'usage.compare_model_unknown', 'unknown compare model');
        }
        return { data: [makeGroup()], group_by: 'server' };
      });
      const api = renderActivity({
        usageGroups: usageGroups as unknown as PortalApi['usageGroups'],
        prefs: { 'activity.compareModel': 'gpt-4o', 'activity.groupByChain': ['server'] },
      });
      // The stored model is tried (and refused), then the groups are refetched without it.
      await waitFor(() => expect(asked).toContain('gpt-4o'));
      await waitFor(() => expect(lastQuery(usageGroups).compare_model).toBeUndefined());
      await waitFor(() =>
        expect(api.setPreference).toHaveBeenCalledWith('activity.compareModel', ''),
      );
      expect(await screen.findByRole('button', { name: 'GPU A' })).toBeInTheDocument();
      expect(
        screen.queryByRole('columnheader', { name: t.activityColCompareCostModel('gpt-4o') }),
      ).not.toBeInTheDocument();
    });

    it('keeps showing the active model when the model list fails to load', async () => {
      const api = renderActivity({
        compareModels: vi.fn(async () => {
          throw new Error('price table unavailable');
        }),
        prefs: { 'activity.compareModel': 'gpt-4o' },
      });
      const header = t.activityColCompareCostModel('gpt-4o');
      expect(await screen.findByRole('columnheader', { name: header })).toBeInTheDocument();
      await waitFor(() => expect(api.compareModels).toHaveBeenCalled());
      const box = screen.getByRole<HTMLInputElement>('combobox', { name: t.compareModelLabel });
      expect(box.value).toBe('gpt-4o');
      // Off is still there and turns the comparison off.
      fireEvent.mouseDown(box);
      fireEvent.click(await screen.findByRole('option', { name: t.compareModelOff }));
      await waitFor(() =>
        expect(screen.queryByRole('columnheader', { name: header })).not.toBeInTheDocument(),
      );
      expect(lastQuery(api.activity).compare_model).toBeUndefined();
    });
  });
}

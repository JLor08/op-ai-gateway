// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Dashboard } from './Dashboard';
import { messages, type Locale } from '../i18n';
import type {
  DashboardResponse,
  VendorAccount,
  VendorAccountUsage,
  VendorLimitReading,
} from '../api';
import type { PortalApi } from './shared/types';

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const MIN = 60_000;
const HOUR = 60 * MIN;
const DAY = 24 * HOUR;
// Relative to the real clock: the dashboard does not inject `now` into the rows.
const at = (offsetMs: number) => new Date(Date.now() + offsetMs).toISOString();

function makeUsage(overrides: Partial<VendorAccountUsage> = {}): VendorAccountUsage {
  return {
    five_hour_pct: 42,
    five_hour_reset_at: at(2 * HOUR + 14 * MIN),
    weekly_pct: 7,
    weekly_reset_at: at(3 * DAY + 4 * HOUR),
    credit_balance: '',
    spend_unit: '',
    spend_limit: '',
    spend_used: '',
    spend_remaining: '',
    spend_used_pct: -1,
    spend_reset_at: null,
    credit_status: '',
    updated_at: at(-5 * MIN),
    ...overrides,
  };
}

// A Codex Business snapshot: no rate-limit window at all, only the spend control.
function makeBusinessUsage(): VendorAccountUsage {
  return makeUsage({
    five_hour_pct: -1,
    five_hour_reset_at: null,
    weekly_pct: -1,
    weekly_reset_at: null,
    spend_unit: 'credit',
    spend_limit: '6000',
    spend_used: '42.5',
    spend_remaining: '5957.5',
    spend_used_pct: 1,
    spend_reset_at: at(6 * DAY + 4 * HOUR),
    credit_status: 'has_credits',
  });
}

// A snapshot the vendor said nothing usable about.
function makeEmptyUsage(overrides: Partial<VendorAccountUsage> = {}): VendorAccountUsage {
  return makeUsage({
    five_hour_pct: -1,
    five_hour_reset_at: null,
    weekly_pct: -1,
    weekly_reset_at: null,
    ...overrides,
  });
}

function makeAccount(overrides: Partial<VendorAccount> = {}): VendorAccount {
  return {
    id: 'va_1',
    vendor: 'openai',
    auth_type: 'api_key',
    name: 'Work OpenAI',
    status: 'active',
    model_prefix: '',
    base_url: '',
    api_key_set: true,
    subscription_connected: false,
    models: [],
    created_at: '2026-09-01T12:00:00Z',
    updated_at: '2026-09-01T12:00:00Z',
    share_level: 'none',
    admin_groups: [],
    system_group_id: '',
    system_group_name: '',
    is_owner: true,
    shared_by: '',
    share_usage_with_members: false,
    decision_emulation: false,
    ...overrides,
  };
}

const dashboard: DashboardResponse = {
  metrics: { requests_24h: 0, tokens_24h: 0, healthy_hosts: '1/1', latency_p95_ms: 0 },
  routes: [],
};

type UsageApi = Pick<
  PortalApi,
  'vendorAccounts' | 'vendorAccountGroups' | 'getVendorAccountCosts' | 'myVendorLimits'
>;

function makeApi(
  accounts: VendorAccount[],
  readings: VendorLimitReading[] = [],
): {
  api: UsageApi;
  vendorAccounts: ReturnType<typeof vi.fn>;
  getVendorAccountCosts: ReturnType<typeof vi.fn>;
} {
  const vendorAccounts = vi.fn().mockResolvedValue({ data: accounts });
  const vendorAccountGroups = vi.fn().mockResolvedValue({ groups: [] });
  const getVendorAccountCosts = vi.fn().mockResolvedValue(monthReport());
  return {
    api: {
      vendorAccounts,
      vendorAccountGroups,
      getVendorAccountCosts,
      myVendorLimits: vi.fn().mockResolvedValue(readings),
    } as unknown as UsageApi,
    vendorAccounts,
    getVendorAccountCosts,
  };
}

// A month report whose single row is the current month: a subscription share
// (estimated) of EUR 5 against an API-equivalent of USD 12.5.
function monthReport() {
  return {
    rows: [
      {
        period_start: '2026-12-01',
        requests: 4,
        input_tokens: 1,
        output_tokens: 1,
        cached_tokens: 0,
        cache_write_tokens: 0,
        api_equiv_usd: 12.5,
        cost: 5,
        cost_unit: 'EUR',
        estimated: true,
        unpriced_requests: 0,
      },
    ],
  };
}

function renderDashboard(
  t: (typeof messages)[Locale],
  props: { api?: UsageApi; vendorAccountsEnabled?: boolean },
) {
  return render(<Dashboard t={t} dashboard={dashboard} productName="X" {...props} />);
}

// The card of one account: the list item whose level-3 heading is the account name.
function cardOf(name: string): HTMLElement {
  const heading = screen.getByRole('heading', { level: 3, name });
  const card = heading.closest('li');
  expect(card).not.toBeNull();
  return card as HTMLElement;
}

function updatedPrefix(t: (typeof messages)[Locale]): string {
  return t.vendorUsageUpdatedAt('').trim();
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  describe(`Dashboard vendor usage section [${locale}]`, () => {
    it('lists each usage-capable account with its visible rows', async () => {
      const { api, vendorAccounts } = makeApi([
        makeAccount({ id: 'va_oai', name: 'Work OpenAI', usage: makeUsage() }),
        makeAccount({
          id: 'va_ant',
          vendor: 'anthropic',
          auth_type: 'subscription',
          name: 'Team Claude Max',
          api_key_set: false,
          subscription_connected: true,
          // Only the weekly window was ever observed.
          usage: makeUsage({ five_hour_pct: -1, five_hour_reset_at: null, weekly_pct: 63 }),
        }),
      ]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });

      const section = await screen.findByRole('region', { name: t.dashboardVendorUsageTitle });
      expect(within(section).getByRole('heading', { level: 2 })).toHaveTextContent(
        t.dashboardVendorUsageTitle,
      );
      expect(vendorAccounts).toHaveBeenCalledTimes(1);

      const openai = cardOf('Work OpenAI');
      expect(within(openai).getByText(t.vendorOpenAI)).toBeInTheDocument();
      expect(within(openai).getByText(t.vendorUsageFiveHour)).toBeInTheDocument();
      expect(within(openai).getByText(t.vendorUsagePercentUsed(42))).toBeInTheDocument();
      expect(within(openai).getByText(t.vendorUsageWeekly)).toBeInTheDocument();
      expect(within(openai).getByText(t.vendorUsagePercentUsed(7))).toBeInTheDocument();
      // Exactly one "last updated" caption per card: the rows component draws it.
      expect(within(openai).getAllByText(new RegExp(updatedPrefix(t)))).toHaveLength(1);

      const claude = cardOf('Team Claude Max');
      expect(within(claude).getByText(t.vendorAnthropic)).toBeInTheDocument();
      expect(within(claude).getByText(t.vendorUsageWeekly)).toBeInTheDocument();
      expect(within(claude).getByText(t.vendorUsagePercentUsed(63))).toBeInTheDocument();
      // No 5-hour row for a window the vendor never reported.
      expect(within(claude).queryByText(t.vendorUsageFiveHour)).toBeNull();
      expect(within(claude).getAllByText(new RegExp(updatedPrefix(t)))).toHaveLength(1);

      expect(within(section).getAllByRole('listitem')).toHaveLength(2);
    });

    it('lists a member-only row that carries usage (the owner opted in)', async () => {
      // The member view: not the owner, share_level withheld, the opt-in on and the
      // snapshot present. canReportUsage must accept it.
      const { api } = makeApi([
        makeAccount({
          id: 'va_member',
          vendor: 'anthropic',
          auth_type: 'subscription',
          name: 'Shared Claude Max',
          api_key_set: false,
          subscription_connected: true,
          is_owner: false,
          shared_by: 'Olga Owner',
          share_level: '',
          share_usage_with_members: true,
          usage: makeUsage({ five_hour_pct: 55 }),
        }),
      ]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });

      await screen.findByRole('region', { name: t.dashboardVendorUsageTitle });
      const card = cardOf('Shared Claude Max');
      expect(within(card).getByText(t.vendorUsageFiveHour)).toBeInTheDocument();
      expect(within(card).getByText(t.vendorUsagePercentUsed(55))).toBeInTheDocument();
    });

    it('draws the bars of a card dense (6px)', async () => {
      const { api } = makeApi([makeAccount({ usage: makeUsage() })]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      const card = await waitFor(() => cardOf('Work OpenAI'));
      const bar = within(card).getByRole('progressbar', { name: t.vendorUsageFiveHour });
      expect(bar).toHaveStyle({ height: '6px' });
    });

    it('shows only the credit row for a Business account', async () => {
      const { api } = makeApi([
        makeAccount({
          id: 'va_biz',
          name: 'Codex Business',
          auth_type: 'subscription',
          api_key_set: false,
          subscription_connected: true,
          usage: makeBusinessUsage(),
        }),
      ]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });

      const card = await waitFor(() => cardOf('Codex Business'));
      expect(within(card).getByText(t.vendorUsageSpendLabel)).toBeInTheDocument();
      expect(within(card).queryByText(t.vendorUsageFiveHour)).toBeNull();
      expect(within(card).queryByText(t.vendorUsageWeekly)).toBeNull();
      expect(within(card).getAllByRole('progressbar')).toHaveLength(1);
    });

    it('omits accounts without a visible row and accounts that cannot report usage', async () => {
      const { api } = makeApi([
        makeAccount({ id: 'va_shown', name: 'Shown', usage: makeUsage() }),
        // No snapshot at all.
        makeAccount({ id: 'va_none', name: 'No snapshot' }),
        // Every limit unknown.
        makeAccount({ id: 'va_empty', name: 'Nothing known', usage: makeEmptyUsage() }),
        // A bare has_credits flag has no row either.
        makeAccount({
          id: 'va_flag',
          name: 'Bare credits flag',
          usage: makeEmptyUsage({ credit_status: 'has_credits' }),
        }),
        // A subscription that is not connected cannot report usage, even with a
        // stale snapshot.
        makeAccount({
          id: 'va_sub',
          vendor: 'anthropic',
          auth_type: 'subscription',
          name: 'Not connected',
          api_key_set: false,
          subscription_connected: false,
          usage: makeUsage(),
        }),
      ]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });

      await waitFor(() => cardOf('Shown'));
      expect(screen.getAllByRole('listitem')).toHaveLength(1);
      for (const name of ['No snapshot', 'Nothing known', 'Bare credits flag', 'Not connected']) {
        expect(screen.queryByText(name)).toBeNull();
      }
    });

    it('marks an account that is not active with a status chip, an active one with none', async () => {
      const { api } = makeApi([
        makeAccount({ id: 'va_a', name: 'Active one', usage: makeUsage() }),
        makeAccount({
          id: 'va_r',
          vendor: 'anthropic',
          auth_type: 'subscription',
          name: 'Needs reconnect',
          api_key_set: false,
          subscription_connected: true,
          status: 'needs_reconnect',
          usage: makeUsage(),
        }),
        makeAccount({ id: 'va_d', name: 'Switched off', status: 'disabled', usage: makeUsage() }),
      ]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });

      await waitFor(() => cardOf('Active one'));
      const active = cardOf('Active one');
      expect(within(active).queryByText(t.statusActive)).toBeNull();
      expect(within(active).queryByText(t.statusDisabled)).toBeNull();
      expect(within(active).queryByText(t.vendorAccountStatusNeedsReconnect)).toBeNull();

      expect(
        within(cardOf('Needs reconnect')).getByText(t.vendorAccountStatusNeedsReconnect),
      ).toHaveAttribute('data-status', 'watch');
      expect(within(cardOf('Switched off')).getByText(t.statusDisabled)).toHaveAttribute(
        'data-status',
        'standby',
      );
    });

    it('is hidden, and never calls the API, when the vendor-accounts flag is off', async () => {
      const { api, vendorAccounts } = makeApi([makeAccount({ usage: makeUsage() })]);
      renderDashboard(t, { api, vendorAccountsEnabled: false });
      // Let any (wrongly) started effect and fetch settle.
      await act(async () => {
        await Promise.resolve();
      });
      expect(screen.queryByText(t.dashboardVendorUsageTitle)).toBeNull();
      expect(screen.queryByText('Work OpenAI')).toBeNull();
      expect(vendorAccounts).not.toHaveBeenCalled();
    });

    it('is hidden, and never calls the API, when the flag is not given', async () => {
      const { api, vendorAccounts } = makeApi([makeAccount({ usage: makeUsage() })]);
      renderDashboard(t, { api });
      await act(async () => {
        await Promise.resolve();
      });
      expect(screen.queryByText(t.dashboardVendorUsageTitle)).toBeNull();
      expect(vendorAccounts).not.toHaveBeenCalled();
    });

    it('is hidden without an api, even with the flag on', () => {
      renderDashboard(t, { vendorAccountsEnabled: true });
      expect(screen.queryByText(t.dashboardVendorUsageTitle)).toBeNull();
    });

    it('hides the whole section when no account has a visible row', async () => {
      const { api, vendorAccounts } = makeApi([
        makeAccount({ id: 'va_none', name: 'No snapshot' }),
        makeAccount({ id: 'va_empty', name: 'Nothing known', usage: makeEmptyUsage() }),
      ]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      await waitFor(() => expect(vendorAccounts).toHaveBeenCalled());
      await act(async () => {
        await Promise.resolve();
      });
      expect(screen.queryByText(t.dashboardVendorUsageTitle)).toBeNull();
      expect(screen.queryByText(t.vendorUsageEmpty)).toBeNull();
      // The rest of the dashboard is untouched.
      expect(screen.getByRole('table')).toBeInTheDocument();
    });

    it('hides the section, and leaves the dashboard standing, when the read fails', async () => {
      const vendorAccounts = vi.fn().mockRejectedValue(new Error('boom'));
      const api = {
        vendorAccounts,
        vendorAccountGroups: vi.fn().mockResolvedValue({ groups: [] }),
      } as unknown as UsageApi;
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      await waitFor(() => expect(vendorAccounts).toHaveBeenCalled());
      await act(async () => {
        await Promise.resolve();
      });
      expect(screen.queryByText(t.dashboardVendorUsageTitle)).toBeNull();
      expect(screen.getByRole('table')).toBeInTheDocument();
    });
  });

  describe(`Dashboard vendor usage section: reads only the stored snapshot [${locale}]`, () => {
    beforeEach(() => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
    });

    it('re-reads the list on an interval and never asks the vendor to refresh', async () => {
      const refreshUsage = vi.fn();
      const vendorAccounts = vi
        .fn()
        .mockResolvedValueOnce({
          data: [makeAccount({ usage: makeUsage({ five_hour_pct: 42 }) })],
        })
        .mockResolvedValue({
          data: [makeAccount({ usage: makeUsage({ five_hour_pct: 55 }) })],
        });
      const api = {
        vendorAccounts,
        refreshUsage,
        vendorAccountGroups: vi.fn().mockResolvedValue({ groups: [] }),
      } as unknown as UsageApi;
      renderDashboard(t, { api, vendorAccountsEnabled: true });

      expect(await screen.findByText(t.vendorUsagePercentUsed(42))).toBeInTheDocument();
      expect(vendorAccounts).toHaveBeenCalledTimes(1);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(60_000);
      });
      expect(await screen.findByText(t.vendorUsagePercentUsed(55))).toBeInTheDocument();
      expect(vendorAccounts.mock.calls.length).toBeGreaterThanOrEqual(2);
      expect(refreshUsage).not.toHaveBeenCalled();
    });
  });

  describe(`Dashboard vendor cost line [${locale}]`, () => {
    it('shows the month line on an operable account and asks for the month report', async () => {
      const { api, getVendorAccountCosts } = makeApi([
        makeAccount({ id: 'va_own', name: 'Mine', usage: makeUsage() }),
      ]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });

      const card = await waitFor(() => cardOf('Mine'));
      const line = await within(card).findByText(/≈ € 5\.0000/);
      expect(line.textContent).toContain(t.vendorCostMonthLine('', '≈ € 5.0000', '12.50').slice(2));
      expect(getVendorAccountCosts).toHaveBeenCalledTimes(1);
      const [id, params] = getVendorAccountCosts.mock.calls[0];
      expect(id).toBe('va_own');
      expect(params.period).toBe('month');
      expect(params.tzOffset).toBe(-new Date().getTimezoneOffset());
    });

    it('names the month from the report, not from the render time', async () => {
      const { api, getVendorAccountCosts } = makeApi([
        makeAccount({ id: 'va_own', name: 'Mine', usage: makeUsage() }),
      ]);
      const report = monthReport();
      report.rows[0].period_start = '2025-03-01';
      getVendorAccountCosts.mockResolvedValue(report);
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      const card = await waitFor(() => cardOf('Mine'));
      const line = await within(card).findByText(/12\.50/);
      const march = new Date(2025, 2, 1).toLocaleDateString(undefined, { month: 'long' });
      expect(line.textContent?.startsWith(`${march}:`)).toBe(true);
    });

    it('shows the line for a co-manager of a shared account', async () => {
      const { api, getVendorAccountCosts } = makeApi([
        makeAccount({
          id: 'va_cm',
          name: 'Team',
          is_owner: false,
          share_level: 'shared',
          usage: makeUsage(),
        }),
      ]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      const card = await waitFor(() => cardOf('Team'));
      await within(card).findByText(/12\.50/);
      expect(getVendorAccountCosts).toHaveBeenCalledTimes(1);
    });

    it('leaves the line and the call out for a member who cannot operate the account', async () => {
      const { api, getVendorAccountCosts } = makeApi([
        makeAccount({
          id: 'va_member',
          name: 'Shared',
          is_owner: false,
          shared_by: 'Olga',
          share_level: '',
          share_usage_with_members: true,
          usage: makeUsage(),
        }),
      ]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      const card = await waitFor(() => cardOf('Shared'));
      await act(async () => {
        await Promise.resolve();
      });
      expect(within(card).queryByText(/12\.50/)).toBeNull();
      expect(getVendorAccountCosts).not.toHaveBeenCalled();
    });

    it('keeps the card when the report cannot be read', async () => {
      const { api, getVendorAccountCosts } = makeApi([
        makeAccount({ id: 'va_own', name: 'Mine', usage: makeUsage() }),
      ]);
      getVendorAccountCosts.mockRejectedValue(new Error('403'));
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      const card = await waitFor(() => cardOf('Mine'));
      await waitFor(() => expect(getVendorAccountCosts).toHaveBeenCalled());
      expect(within(card).queryByText(/12\.50/)).toBeNull();
      expect(within(card).getByText(t.vendorUsageFiveHour)).toBeInTheDocument();
    });
  });

  describe(`Dashboard vendor limit warning [${locale}]`, () => {
    const reading = (status: VendorLimitReading['status']): VendorLimitReading => ({
      kind: 'per_user',
      account_id: 'va_own',
      spend: 12,
      amount: 10,
      currency: 'EUR',
      period: 'month',
      reset: '2026-12-31T00:00:00Z',
      tolerance_pct: 10,
      status,
    });
    const accounts = () => [makeAccount({ id: 'va_own', name: 'Mine', usage: makeUsage() })];
    // A reading whose spend could not be read: no spend, the fail-open ok status.
    const failed: VendorLimitReading = {
      kind: 'total',
      account_id: 'va_own',
      amount: 10,
      currency: 'EUR',
      period: 'month',
      reset: '2026-12-31T00:00:00Z',
      tolerance_pct: 10,
      status: 'ok',
      failed: true,
    };

    it('shows the tolerance warning for a warning reading', async () => {
      const { api } = makeApi(accounts(), [reading('ok'), reading('warning')]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      expect(await screen.findByText(t.vendorLimitsDashboardWarning)).toBeInTheDocument();
      expect(screen.queryByText(t.vendorLimitsDashboardBlocked)).toBeNull();
    });

    it('shows the blocked line, which wins over a warning', async () => {
      const { api } = makeApi(accounts(), [reading('warning'), reading('blocked')]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      expect(await screen.findByText(t.vendorLimitsDashboardBlocked)).toBeInTheDocument();
      expect(screen.queryByText(t.vendorLimitsDashboardWarning)).toBeNull();
    });

    it('shows no line when every reading is ok', async () => {
      const { api } = makeApi(accounts(), [reading('ok')]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      await waitFor(() => cardOf('Mine'));
      expect(screen.queryByText(t.vendorLimitsDashboardWarning)).toBeNull();
      expect(screen.queryByText(t.vendorLimitsDashboardBlocked)).toBeNull();
      expect(screen.queryByText(t.vendorLimitsDashboardUnavailable)).toBeNull();
    });

    it('shows the unavailable line for a failed reading, never reading it as ok', async () => {
      const { api } = makeApi(accounts(), [reading('ok'), failed]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      expect(await screen.findByText(t.vendorLimitsDashboardUnavailable)).toBeInTheDocument();
    });

    it('lets a warning win over a failed reading', async () => {
      const { api } = makeApi(accounts(), [failed, reading('warning')]);
      renderDashboard(t, { api, vendorAccountsEnabled: true });
      expect(await screen.findByText(t.vendorLimitsDashboardWarning)).toBeInTheDocument();
      expect(screen.queryByText(t.vendorLimitsDashboardUnavailable)).toBeNull();
    });
  });
}

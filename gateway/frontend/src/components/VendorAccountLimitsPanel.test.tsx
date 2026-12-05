// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { VendorAccountLimitsPanel } from './VendorAccountLimitsPanel';
import { ToastProvider } from './shared/ToastProvider';
import { messages, type Locale } from '../i18n';
import type { PortalApi } from './shared/types';
import type { VendorAccountLimits } from '../api';

afterEach(cleanup);

type LimitsApi = Pick<PortalApi, 'getVendorAccountLimits' | 'setVendorAccountLimits'>;

function setup(locale: Locale, initial: VendorAccountLimits) {
  const getVendorAccountLimits = vi.fn<PortalApi['getVendorAccountLimits']>(async () => initial);
  const setVendorAccountLimits = vi.fn<PortalApi['setVendorAccountLimits']>(async (_id, body) => ({
    ...initial,
    per_user: body.per_user,
    total: body.total,
  }));
  const api = { getVendorAccountLimits, setVendorAccountLimits } as LimitsApi;
  render(
    <ToastProvider>
      <VendorAccountLimitsPanel t={messages[locale]} api={api} accountId="va_1" />
    </ToastProvider>,
  );
  return { getVendorAccountLimits, setVendorAccountLimits };
}

const EMPTY: VendorAccountLimits = { per_user: null, total: null, users: [] };

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  describe(`VendorAccountLimitsPanel [${locale}]`, () => {
    it('loads the limits and renders the two scope rows', async () => {
      const { getVendorAccountLimits } = setup(locale, EMPTY);
      expect(await screen.findByText(t.vendorLimitsPerUser)).toBeInTheDocument();
      expect(screen.getByText(t.vendorLimitsTotal)).toBeInTheDocument();
      expect(getVendorAccountLimits).toHaveBeenCalledWith('va_1');
      expect(screen.getAllByLabelText(t.vendorLimitAmountLabel)).toHaveLength(2);
    });

    it('saves a per-user limit with a null total and the default (null) tolerance', async () => {
      const { setVendorAccountLimits } = setup(locale, EMPTY);
      const [perUserAmount] = await screen.findAllByLabelText(t.vendorLimitAmountLabel);
      fireEvent.change(perUserAmount, { target: { value: '30' } });
      fireEvent.click(screen.getByRole('button', { name: t.vendorLimitsSave }));
      await waitFor(() =>
        expect(setVendorAccountLimits).toHaveBeenCalledWith('va_1', {
          per_user: { amount: 30, currency: 'EUR', period: 'month', tolerance_pct: null },
          total: null,
        }),
      );
    });

    it('sends null for a scope that is removed with its button', async () => {
      const { setVendorAccountLimits } = setup(locale, {
        per_user: { amount: 10, currency: 'USD', period: 'week', tolerance_pct: 15 },
        total: { amount: 100, currency: 'EUR', period: 'month', tolerance_pct: 10 },
        users: [],
      });
      const remove = await screen.findByRole('button', {
        name: `${t.vendorLimitsRemove}: ${t.vendorLimitsPerUser}`,
      });
      fireEvent.click(remove);
      fireEvent.click(screen.getByRole('button', { name: t.vendorLimitsSave }));
      await waitFor(() =>
        expect(setVendorAccountLimits).toHaveBeenCalledWith('va_1', {
          per_user: null,
          total: { amount: 100, currency: 'EUR', period: 'month', tolerance_pct: 10 },
        }),
      );
    });

    it('round-trips a stored limit unchanged', async () => {
      const { setVendorAccountLimits } = setup(locale, {
        per_user: { amount: 12.5, currency: 'USD', period: 'day', tolerance_pct: 0 },
        total: null,
        users: [],
      });
      await screen.findByText(t.vendorLimitsPerUser);
      fireEvent.click(screen.getByRole('button', { name: t.vendorLimitsSave }));
      await waitFor(() =>
        expect(setVendorAccountLimits).toHaveBeenCalledWith('va_1', {
          per_user: { amount: 12.5, currency: 'USD', period: 'day', tolerance_pct: 0 },
          total: null,
        }),
      );
    });

    it('disables save for a tolerance above 100', async () => {
      setup(locale, EMPTY);
      const [amount] = await screen.findAllByLabelText(t.vendorLimitAmountLabel);
      fireEvent.change(amount, { target: { value: '5' } });
      fireEvent.change(screen.getAllByLabelText(t.vendorLimitToleranceLabel)[0], {
        target: { value: '150' },
      });
      expect(screen.getByRole('button', { name: t.vendorLimitsSave })).toBeDisabled();
    });

    it('shows the total reading and the per-user rows with their statuses', async () => {
      setup(locale, {
        per_user: { amount: 10, currency: 'EUR', period: 'month', tolerance_pct: 10 },
        total: { amount: 100, currency: 'EUR', period: 'month', tolerance_pct: 10 },
        total_reading: {
          kind: 'total',
          spend: 105,
          amount: 100,
          currency: 'EUR',
          period: 'month',
          reset: '2026-12-31T00:00:00Z',
          tolerance_pct: 10,
          status: 'warning',
        },
        users: [
          { key: 'u1', label: 'Alice', kind: 'user', spend: 4, currency: 'EUR', status: 'ok' },
          { key: 'u2', label: 'Bob', kind: 'user', spend: 12, currency: 'EUR', status: 'blocked' },
          {
            key: 'u3',
            label: '',
            kind: 'user',
            deleted: true,
            spend: 1,
            currency: 'EUR',
            status: 'ok',
          },
        ],
      });
      expect(
        await screen.findByText(t.vendorLimitFigures('105.00', '100.00', 'EUR')),
      ).toBeVisible();
      expect(screen.getByText(t.vendorLimitStatusWarning)).toBeInTheDocument();
      const table = screen.getByRole('table', { name: t.vendorLimitsUsersTitle });
      const alice = within(table).getByText('Alice').closest('tr') as HTMLElement;
      expect(within(alice).getByText(t.vendorLimitStatusOk)).toBeInTheDocument();
      const bob = within(table).getByText('Bob').closest('tr') as HTMLElement;
      expect(within(bob).getByText(t.vendorLimitStatusBlocked)).toBeInTheDocument();
      expect(within(table).getByText(t.vendorLimitsDeletedUser)).toBeInTheDocument();
    });

    it('shows the conversion hint next to the per-user scope when the backend flags it', async () => {
      setup(locale, {
        per_user: { amount: 50, currency: 'USD', period: 'month', tolerance_pct: 10 },
        total: null,
        users: [
          {
            key: 'u1',
            label: 'Alice',
            kind: 'user',
            spend: 0,
            currency: 'USD',
            status: 'ok',
            conversion_missing: true,
          },
        ],
        per_user_conversion_missing: true,
      });
      const title = await screen.findByText(t.vendorLimitsPerUser);
      const hint = screen.getByText(t.vendorLimitConversionMissing);
      expect(title.parentElement).toContainElement(hint);
    });

    it('shows no conversion hint without the flag', async () => {
      setup(locale, {
        per_user: { amount: 50, currency: 'USD', period: 'month', tolerance_pct: 10 },
        total: null,
        users: [
          { key: 'u1', label: 'Alice', kind: 'user', spend: 3, currency: 'USD', status: 'ok' },
        ],
      });
      await screen.findByText(t.vendorLimitsPerUser);
      expect(screen.queryByText(t.vendorLimitConversionMissing)).not.toBeInTheDocument();
    });

    it('shows a failed total reading as unavailable, not OK', async () => {
      setup(locale, {
        per_user: null,
        total: { amount: 100, currency: 'EUR', period: 'month', tolerance_pct: 10 },
        total_reading: {
          kind: 'total',
          amount: 100,
          currency: 'EUR',
          period: 'month',
          reset: '2026-12-31T00:00:00Z',
          tolerance_pct: 10,
          status: 'ok',
          failed: true,
        },
        users: [],
      });
      expect(await screen.findByText(t.vendorLimitStatusUnavailable)).toBeInTheDocument();
      expect(screen.queryByText(t.vendorLimitStatusOk)).not.toBeInTheDocument();
    });
  });
}

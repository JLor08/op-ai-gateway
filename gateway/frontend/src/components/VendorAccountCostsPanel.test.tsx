// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { VendorAccountCostsPanel } from './VendorAccountCostsPanel';
import { messages, type Locale } from '../i18n';
import type { PortalApi } from './shared/types';
import type { VendorCostFigures, VendorCostReport } from '../api';

afterEach(cleanup);

function figures(overrides: Partial<VendorCostFigures> = {}): VendorCostFigures {
  return {
    requests: 3,
    input_tokens: 100,
    output_tokens: 50,
    cached_tokens: 0,
    cache_write_tokens: 0,
    api_equiv_usd: 1.25,
    cost: 0.5,
    cost_unit: 'EUR',
    estimated: false,
    unpriced_requests: 0,
    ...overrides,
  };
}

function report(overrides: Partial<VendorCostReport> = {}): VendorCostReport {
  return {
    rows: [
      { period_start: '2026-12-03', ...figures({ cost: 0.5, estimated: true }) },
      { period_start: '2026-12-04', ...figures({ cost: 0.25, cost_unit: 'EUR' }) },
      { period_start: '2026-12-05', ...figures({ cost: 0, cost_unit: '', api_equiv_usd: 0.1 }) },
    ],
    ...overrides,
  };
}

function setup(locale: Locale, make: (p: Record<string, unknown>) => VendorCostReport) {
  const getVendorAccountCosts = vi.fn(async (_id: string, params: Record<string, unknown>) =>
    make(params),
  );
  const api = { getVendorAccountCosts } as unknown as Pick<PortalApi, 'getVendorAccountCosts'>;
  render(<VendorAccountCostsPanel t={messages[locale]} api={api} accountId="va_1" />);
  return { getVendorAccountCosts };
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  describe(`VendorAccountCostsPanel [${locale}]`, () => {
    it('renders the day rows with an estimate marker and an em dash for unpriced', async () => {
      const { getVendorAccountCosts } = setup(locale, () => report());
      expect(
        await screen.findByRole('heading', { level: 2, name: t.vendorCostsTitle }),
      ).toBeTruthy();
      const first = await screen.findByRole('row', { name: /2026-12-03/ });
      expect(within(first).getByText('≈ € 0.5000')).toBeTruthy();
      const second = screen.getByRole('row', { name: /2026-12-04/ });
      expect(within(second).getByText('€ 0.2500')).toBeTruthy();
      const third = screen.getByRole('row', { name: /2026-12-05/ });
      expect(within(third).getByText('—')).toBeTruthy();
      expect(getVendorAccountCosts).toHaveBeenCalledTimes(1);
      const params = getVendorAccountCosts.mock.calls[0][1];
      expect(params.period).toBe('day');
      expect(params.by).toBeUndefined();
      expect(typeof params.tzOffset).toBe('number');
      expect(params.tzOffset).toBe(-new Date().getTimezoneOffset());
      expect(new Date(params.to as string).toISOString()).toBe(params.to);
      expect(new Date(params.from as string).toISOString()).toBe(params.from);
      expect(screen.getByText(t.vendorCostsEstimateNote)).toBeTruthy();
    });

    it('names the estimate in a tooltip on estimated cells, lines included', async () => {
      setup(locale, () =>
        report({
          subscription: {
            month: '2026-12',
            api_equiv_usd: 150,
            monthly_price: 100,
            currency: 'EUR',
            ratio: 1.5,
          },
          windows: [
            {
              reset_at: '2026-12-10T10:00:00Z',
              minutes: 10080,
              observed_pct_rise: 12,
              observed_cost: 3,
              gateway_cost: 2,
              unexplained_cost: 1,
              currency: 'EUR',
              factor_established: true,
            },
          ],
          credits: {
            period_end: '2026-12-31T00:00:00Z',
            used: '42.5',
            limit: '6000',
            cost: 0.7,
            currency: 'EUR',
          },
        }),
      );
      const cell = await screen.findByText('≈ € 0.5000');
      expect(cell).toHaveAttribute('aria-label', t.vendorCostsEstimateNote);
      // An exact cost has no such tooltip.
      expect(screen.getByText('€ 0.2500')).not.toHaveAttribute('aria-label');
      expect(screen.getByText(/12 %|12%/)).toHaveAttribute('aria-label', t.vendorCostsEstimateNote);
      expect(screen.getByText(/42\.5\/6000/)).toHaveAttribute(
        'aria-label',
        t.vendorCostsEstimateNote,
      );
    });

    it('switches to week and month', async () => {
      const { getVendorAccountCosts } = setup(locale, () => report());
      await screen.findByRole('row', { name: /2026-12-03/ });
      fireEvent.click(screen.getByRole('button', { name: t.vendorCostsPeriodWeek }));
      await waitFor(() =>
        expect(getVendorAccountCosts).toHaveBeenLastCalledWith(
          'va_1',
          expect.objectContaining({ period: 'week' }),
        ),
      );
      fireEvent.click(screen.getByRole('button', { name: t.vendorCostsPeriodMonth }));
      await waitFor(() =>
        expect(getVendorAccountCosts).toHaveBeenLastCalledWith(
          'va_1',
          expect.objectContaining({ period: 'month' }),
        ),
      );
    });

    it('shows the by-user breakdown with deleted and empty-key labels', async () => {
      const { getVendorAccountCosts } = setup(locale, (p) =>
        p.by === 'user'
          ? report({
              breakdown: [
                { key: 'u1', label: 'Alice', kind: 'user', ...figures({ cost: 1 }) },
                {
                  key: 'usr_deadbeef1234',
                  label: '',
                  kind: 'user',
                  deleted: true,
                  ...figures({ cost: 0.3 }),
                },
                {
                  key: 'svc_cafebabe5678',
                  label: '',
                  kind: 'service',
                  deleted: true,
                  ...figures({ cost: 0.2 }),
                },
                { key: 'svc1', label: 'CI bot', kind: 'service', ...figures({ cost: 0.1 }) },
                { key: '', label: '', kind: 'user', ...figures({ cost: 0, cost_unit: '' }) },
              ],
            })
          : report(),
      );
      await screen.findByRole('row', { name: /2026-12-03/ });
      fireEvent.click(screen.getByRole('button', { name: t.vendorCostsByUser }));
      await waitFor(() =>
        expect(getVendorAccountCosts).toHaveBeenLastCalledWith(
          'va_1',
          expect.objectContaining({ by: 'user' }),
        ),
      );
      expect(await screen.findByText('Alice')).toBeTruthy();
      expect(screen.getByText('CI bot')).toBeTruthy();
      expect(screen.getByText(t.vendorCostsDeletedUser('usr_dead'))).toBeTruthy();
      expect(screen.getByText(t.vendorCostsDeletedService('svc_cafe'))).toBeTruthy();
      expect(screen.getByText(t.vendorCostsNoUser)).toBeTruthy();
    });

    it('shows the by-model breakdown', async () => {
      const { getVendorAccountCosts } = setup(locale, (p) =>
        p.by === 'model'
          ? report({
              breakdown: [{ key: 'gpt-5', label: 'gpt-5', kind: 'model', ...figures() }],
            })
          : report(),
      );
      await screen.findByRole('row', { name: /2026-12-03/ });
      fireEvent.click(screen.getByRole('button', { name: t.vendorCostsByModel }));
      expect(await screen.findByText('gpt-5')).toBeTruthy();
      // The toggle is exclusive but can be released again.
      fireEvent.click(screen.getByRole('button', { name: t.vendorCostsByModel }));
      await waitFor(() => expect(getVendorAccountCosts.mock.calls.at(-1)?.[1].by).toBeUndefined());
    });

    it('renders unconvertible USD separately and never sums it into EUR', async () => {
      setup(locale, () =>
        report({
          rows: [{ period_start: '2026-12-03', ...figures({ cost: 1, cost_usd_extra: 2 }) }],
        }),
      );
      expect(await screen.findByText('€ 1.0000 + $ 2.0000')).toBeTruthy();
    });

    it('shows the subscription value, window and credit lines', async () => {
      setup(locale, () =>
        report({
          subscription: {
            month: '2026-12',
            api_equiv_usd: 150,
            monthly_price: 100,
            currency: 'EUR',
            ratio: 1.5,
          },
          windows: [
            {
              reset_at: '2026-12-10T10:00:00Z',
              minutes: 10080,
              observed_pct_rise: 12,
              observed_cost: 3,
              gateway_cost: 2,
              unexplained_cost: 1,
              currency: 'EUR',
              factor_established: true,
            },
          ],
          credits: {
            period_end: '2026-12-31T00:00:00Z',
            used: '42.5',
            limit: '6000',
            cost: 0.7,
            currency: 'EUR',
          },
        }),
      );
      const sub = await screen.findByText(/150\.00/);
      expect(sub.textContent).toContain('€ 100.00');
      expect(sub.textContent).toContain('1.5×');
      const win = screen.getByText(/12 %|12%/);
      expect(win.textContent).toContain('€ 3.0000');
      expect(win.textContent).toContain('€ 2.0000');
      const credits = screen.getByText(/42\.5\/6000/);
      expect(credits.textContent).toContain('≈ € 0.7000');
    });

    it('omits the ratio when the price cannot be converted', async () => {
      setup(locale, () =>
        report({
          subscription: {
            month: '2026-12',
            api_equiv_usd: 150,
            monthly_price: 100,
            currency: 'EUR',
            ratio: 0,
          },
        }),
      );
      const sub = await screen.findByText(/150\.00/);
      expect(sub.textContent).not.toContain('×');
    });

    it('shows an error text when the report cannot be read', async () => {
      const getVendorAccountCosts = vi.fn(async () => {
        throw new Error('boom');
      });
      render(
        <VendorAccountCostsPanel
          t={t}
          api={{ getVendorAccountCosts } as unknown as Pick<PortalApi, 'getVendorAccountCosts'>}
          accountId="va_1"
        />,
      );
      expect(await screen.findByText(/boom/)).toBeTruthy();
    });
  });
}

describe('VendorAccountCostsPanel copy', () => {
  it('uses the specified wording', () => {
    expect(messages.de.vendorCostsTitle).toBe('Kosten');
    expect(messages.en.vendorCostsTitle).toBe('Costs');
    expect(
      messages.de.vendorCostsSubscriptionLine('Dezember 2026', '150.00', '€ 100.00', '1.5'),
    ).toBe('Abo-Wert Dezember 2026: API-Gegenwert 150.00 $ bei € 100.00 Abo-Preis → 1.5×');
    expect(
      messages.en.vendorCostsSubscriptionLine('December 2026', '150.00', '€ 100.00', '1.5'),
    ).toBe('Subscription value December 2026: API-equivalent $150.00 at € 100.00 price → 1.5×');
    expect(messages.de.vendorCostsWindowLine('1.1.', '12', '€ 3', '€ 2')).toBe(
      'Fenster bis 1.1.: 12 % verbraucht ≈ € 3, davon über Gateway ≈ € 2',
    );
    expect(messages.en.vendorCostsCreditsLine('1/1/2027', '1', '6000', '€ 0.7')).toBe(
      'Credits until 1/1/2027: 1/6000 ≈ € 0.7',
    );
    expect(messages.de.vendorCostsEstimateNote).toBe(
      '≈ geschätzt aus dem Nutzungsfenster des Anbieters',
    );
    expect(messages.de.vendorCostMonthLine('Dezember', '≈ € 5.0000', '12.50')).toBe(
      'Dezember: ≈ € 5.0000 · API-Gegenwert 12.50 $',
    );
    expect(messages.en.vendorCostMonthLine('December', '≈ € 5.0000', '12.50')).toBe(
      'December: ≈ € 5.0000 · API-equivalent $12.50',
    );
  });
});

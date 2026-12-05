// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { LimitsEditor } from './LimitsEditor';
import { messages, type Locale } from '../../i18n';
import { EMPTY_LIMIT_CONFIG, type LimitConfig } from '../../api';

afterEach(cleanup);

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  // Drives a period SelectField (non-native MUI Select) at the given index
  // among the (possibly several, same-labelled) period dropdowns: open it,
  // then click the matching option.
  function pickPeriod(index: number, optionLabel: string) {
    fireEvent.mouseDown(screen.getAllByLabelText(t.limitPeriodLabel)[index]);
    fireEvent.click(screen.getByRole('option', { name: optionLabel }));
  }

  describe(`LimitsEditor [${locale}]`, () => {
    it('renders the four optional limit blocks with their fields', () => {
      render(<LimitsEditor t={t} idPrefix="svc" value={EMPTY_LIMIT_CONFIG} onChange={() => {}} />);
      expect(screen.getByText(t.limitRateTitle)).toBeInTheDocument();
      expect(screen.getByLabelText(t.limitRateRequestsLabel)).toBeInTheDocument();
      expect(screen.getByLabelText(t.limitRateWindowLabel)).toBeInTheDocument();

      expect(screen.getByText(t.limitRequestQuotaTitle)).toBeInTheDocument();
      expect(screen.getByLabelText(t.limitRequestQuotaLabel)).toBeInTheDocument();

      expect(screen.getByText(t.limitTokenQuotaTitle)).toBeInTheDocument();
      expect(screen.getByLabelText(t.limitTokenQuotaLabel)).toBeInTheDocument();

      expect(screen.getByText(t.limitCostBudgetTitle)).toBeInTheDocument();
      expect(screen.getByLabelText(t.limitCostBudgetLabel)).toBeInTheDocument();

      expect(screen.getByText(t.vendorLimitBudgetTitle)).toBeInTheDocument();
      expect(screen.getByLabelText(t.vendorLimitAmountLabel)).toBeInTheDocument();
      expect(screen.getByLabelText(t.vendorLimitCurrencyLabel)).toBeInTheDocument();
      expect(screen.getByLabelText(t.vendorLimitToleranceLabel)).toBeInTheDocument();

      // 4 period dropdowns (rate has none — it uses a window in seconds, not a
      // calendar period; the vendor budget is the fourth).
      expect(screen.getAllByLabelText(t.limitPeriodLabel)).toHaveLength(4);
    });

    it('reports a rate-limit edit via onChange', () => {
      const onChange = vi.fn();
      render(<LimitsEditor t={t} idPrefix="svc" value={EMPTY_LIMIT_CONFIG} onChange={onChange} />);
      fireEvent.change(screen.getByLabelText(t.limitRateRequestsLabel), {
        target: { value: '100' },
      });
      expect(onChange).toHaveBeenCalledWith({ ...EMPTY_LIMIT_CONFIG, rate_requests: 100 });
    });

    it('reports the request-quota number and its own paired period independently', () => {
      const onChange = vi.fn();
      render(<LimitsEditor t={t} idPrefix="svc" value={EMPTY_LIMIT_CONFIG} onChange={onChange} />);

      fireEvent.change(screen.getByLabelText(t.limitRequestQuotaLabel), {
        target: { value: '10000' },
      });
      expect(onChange).toHaveBeenCalledWith({ ...EMPTY_LIMIT_CONFIG, request_quota: 10000 });

      // The period dropdowns render in declaration order: request-/token-quota,
      // cost-budget — so index 0 is the request-quota period.
      pickPeriod(0, t.limitPeriodDay);
      expect(onChange).toHaveBeenCalledWith({ ...EMPTY_LIMIT_CONFIG, request_quota_period: 'day' });
    });

    it('reports the token-quota and cost-budget periods independently (index 1 / 2)', () => {
      const onChange = vi.fn();
      render(<LimitsEditor t={t} idPrefix="svc" value={EMPTY_LIMIT_CONFIG} onChange={onChange} />);

      pickPeriod(1, t.limitPeriodWeek);
      expect(onChange).toHaveBeenLastCalledWith({
        ...EMPTY_LIMIT_CONFIG,
        token_quota_period: 'week',
      });

      pickPeriod(2, t.limitPeriodMonth);
      expect(onChange).toHaveBeenLastCalledWith({
        ...EMPTY_LIMIT_CONFIG,
        cost_budget_period: 'month',
      });
    });

    it('fills in EUR and month with the first vendor budget amount, tolerance untouched (null)', () => {
      const onChange = vi.fn();
      render(<LimitsEditor t={t} idPrefix="svc" value={EMPTY_LIMIT_CONFIG} onChange={onChange} />);
      fireEvent.change(screen.getByLabelText(t.vendorLimitAmountLabel), {
        target: { value: '25.5' },
      });
      expect(onChange).toHaveBeenCalledWith({
        ...EMPTY_LIMIT_CONFIG,
        vendor_cost_budget: 25.5,
        vendor_cost_budget_currency: 'EUR',
        vendor_cost_budget_period: 'month',
        vendor_cost_tolerance_pct: null,
      });
    });

    it('sends the typed tolerance, the chosen currency and period', () => {
      const onChange = vi.fn();
      const value: LimitConfig = {
        ...EMPTY_LIMIT_CONFIG,
        vendor_cost_budget: 20,
        vendor_cost_budget_currency: 'EUR',
        vendor_cost_budget_period: 'month',
      };
      render(<LimitsEditor t={t} idPrefix="svc" value={value} onChange={onChange} />);
      fireEvent.change(screen.getByLabelText(t.vendorLimitToleranceLabel), {
        target: { value: '25' },
      });
      expect(onChange).toHaveBeenLastCalledWith({ ...value, vendor_cost_tolerance_pct: 25 });

      fireEvent.mouseDown(screen.getByLabelText(t.vendorLimitCurrencyLabel));
      fireEvent.click(screen.getByRole('option', { name: '$' }));
      expect(onChange).toHaveBeenLastCalledWith({ ...value, vendor_cost_budget_currency: 'USD' });

      pickPeriod(3, t.limitPeriodWeek);
      expect(onChange).toHaveBeenLastCalledWith({ ...value, vendor_cost_budget_period: 'week' });
    });

    it('clears all four vendor fields when the amount goes back to 0', () => {
      const onChange = vi.fn();
      const value: LimitConfig = {
        ...EMPTY_LIMIT_CONFIG,
        vendor_cost_budget: 20,
        vendor_cost_budget_currency: 'USD',
        vendor_cost_budget_period: 'day',
        vendor_cost_tolerance_pct: 5,
      };
      render(<LimitsEditor t={t} idPrefix="svc" value={value} onChange={onChange} />);
      fireEvent.change(screen.getByLabelText(t.vendorLimitAmountLabel), { target: { value: '' } });
      expect(onChange).toHaveBeenCalledWith(EMPTY_LIMIT_CONFIG);
    });

    it('keeps an existing vendor budget when another field is edited', () => {
      const onChange = vi.fn();
      const value: LimitConfig = {
        ...EMPTY_LIMIT_CONFIG,
        vendor_cost_budget: 20,
        vendor_cost_budget_currency: 'USD',
        vendor_cost_budget_period: 'day',
        vendor_cost_tolerance_pct: 5,
      };
      render(<LimitsEditor t={t} idPrefix="svc" value={value} onChange={onChange} />);
      fireEvent.change(screen.getByLabelText(t.limitRateRequestsLabel), {
        target: { value: '7' },
      });
      expect(onChange).toHaveBeenCalledWith({ ...value, rate_requests: 7 });
    });

    it('shows the vendor spend, status, reset and the missing-conversion hint', () => {
      const value: LimitConfig = {
        ...EMPTY_LIMIT_CONFIG,
        vendor_cost_budget: 50,
        vendor_cost_budget_currency: 'EUR',
        vendor_cost_budget_period: 'month',
      };
      render(
        <LimitsEditor
          t={t}
          idPrefix="svc"
          value={value}
          onChange={() => {}}
          usage={{
            requests_this_period: 0,
            tokens_this_period: 0,
            cost_this_period: 0,
            vendor_cost: {
              kind: 'budget',
              spend: 52,
              amount: 50,
              currency: 'EUR',
              period: 'month',
              reset: '2026-12-31T00:00:00Z',
              tolerance_pct: 10,
              status: 'warning',
              conversion_missing: true,
            },
          }}
        />,
      );
      expect(screen.getByText(t.vendorLimitFigures('52.00', '50.00', 'EUR'))).toBeInTheDocument();
      expect(screen.getByText(t.vendorLimitStatusWarning)).toBeInTheDocument();
      expect(screen.getByText(t.vendorLimitConversionMissing)).toBeInTheDocument();
    });

    it('has de and en strings for the vendor limit UI', () => {
      for (const key of [
        'vendorLimitBudgetTitle',
        'vendorLimitStatusOk',
        'vendorLimitStatusWarning',
        'vendorLimitStatusBlocked',
        'vendorLimitConversionMissing',
        'vendorLimitsPerUser',
        'vendorLimitsTotal',
        'vendorLimitsDashboardWarning',
        'vendorLimitsDashboardBlocked',
        'errorVendorLimitInvalid',
      ] as const) {
        expect(t[key]).not.toBe('');
      }
    });

    it('shows a read-only usage line only for a configured (period-set) limit', () => {
      const value: LimitConfig = {
        ...EMPTY_LIMIT_CONFIG,
        request_quota: 10000,
        request_quota_period: 'day',
      };
      render(
        <LimitsEditor
          t={t}
          idPrefix="svc"
          value={value}
          onChange={() => {}}
          usage={{ requests_this_period: 8000, tokens_this_period: 5, cost_this_period: 0 }}
        />,
      );
      expect(screen.getByText(t.limitUsageRequestsLine(8000, 10000))).toBeInTheDocument();
      // Token quota is unconfigured (period ""), so no usage line for it even
      // though the usage DTO happens to carry a nonzero tokens_this_period.
      expect(screen.queryByText(t.limitUsageTokensLine(5, 0))).not.toBeInTheDocument();
    });

    it('shows no usage lines at all when no usage prop is supplied', () => {
      const value: LimitConfig = {
        ...EMPTY_LIMIT_CONFIG,
        cost_budget: 50,
        cost_budget_period: 'month',
      };
      render(<LimitsEditor t={t} idPrefix="svc" value={value} onChange={() => {}} />);
      expect(screen.queryByText(t.limitUsageCostLine(0, 50))).not.toBeInTheDocument();
    });

    it('disables every numeric field and blocks opening the period dropdowns when disabled', () => {
      render(
        <LimitsEditor
          t={t}
          idPrefix="svc"
          value={EMPTY_LIMIT_CONFIG}
          onChange={() => {}}
          disabled
        />,
      );
      expect(screen.getByLabelText(t.limitRateRequestsLabel)).toBeDisabled();
      expect(screen.getByLabelText(t.limitRateWindowLabel)).toBeDisabled();
      expect(screen.getByLabelText(t.limitRequestQuotaLabel)).toBeDisabled();
      expect(screen.getByLabelText(t.limitTokenQuotaLabel)).toBeDisabled();
      expect(screen.getByLabelText(t.limitCostBudgetLabel)).toBeDisabled();

      fireEvent.mouseDown(screen.getAllByLabelText(t.limitPeriodLabel)[0]);
      expect(screen.queryByRole('option', { name: t.limitPeriodDay })).not.toBeInTheDocument();
    });
  });
}

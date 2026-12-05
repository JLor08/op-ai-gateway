// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { messages } from './i18n';
import { combinedCostEur, formatCombinedCost, vendorCostTooltip } from './vendorCost';

describe('combinedCostEur', () => {
  it('adds a EUR vendor cost to the energy cost', () => {
    expect(combinedCostEur(0.5, 0.2, 'EUR')).toBeCloseTo(0.7, 10);
  });
  it('treats a missing unit like EUR and missing vendor cost as zero', () => {
    expect(combinedCostEur(0.5, 0.2)).toBeCloseTo(0.7, 10);
    expect(combinedCostEur(0.5)).toBe(0.5);
    expect(combinedCostEur(undefined)).toBe(0);
  });
  it('keeps a USD vendor cost out of the EUR sum', () => {
    expect(combinedCostEur(0.5, 0.2, 'USD')).toBe(0.5);
  });
});

describe('formatCombinedCost', () => {
  it('formats the EUR sum in the chosen unit', () => {
    expect(
      formatCombinedCost({ cost_eur: 0.5, vendor_cost: 0.2, vendor_cost_unit: 'EUR' }, 'eur', 1),
    ).toBe('€ 0.7000');
  });
  it('renders a USD vendor cost with formatUsd', () => {
    expect(
      formatCombinedCost(
        { vendor_cost: 0.01, vendor_cost_unit: 'USD', vendor_cost_method: 'api_price' },
        'eur',
        1,
      ),
    ).toBe('$ 0.0100');
    expect(
      formatCombinedCost({ cost_eur: 0.5, vendor_cost: 0.01, vendor_cost_unit: 'USD' }, 'eur', 1),
    ).toBe('€ 0.5000 + $ 0.0100');
  });
  it.each(['learned', 'fallback_learned', 'manual'])('prefixes "≈ " for method %s', (m) => {
    const s = formatCombinedCost(
      { vendor_cost: 0.2, vendor_cost_unit: 'EUR', vendor_cost_method: m },
      'eur',
      1,
    );
    expect(s).toBe('≈ € 0.2000');
  });
  it('has no prefix for api_price and renders an em dash with nothing priced', () => {
    expect(
      formatCombinedCost(
        { vendor_cost: 0.2, vendor_cost_unit: 'EUR', vendor_cost_method: 'api_price' },
        'eur',
        1,
      ),
    ).toBe('€ 0.2000');
    expect(formatCombinedCost({ vendor_cost_method: 'none' }, 'eur', 1)).toBe('—');
    expect(formatCombinedCost({ vendor_cost_method: 'learned' }, 'eur', 1)).toBe('—');
  });
});

describe('vendorCostTooltip', () => {
  const t = messages.en;
  it('is undefined for non-vendor rows', () => {
    expect(vendorCostTooltip({ model: 'm', cost_eur: 1 }, t)).toBeUndefined();
  });
  it('shows the API-equivalent and method for a priced row', () => {
    const s = vendorCostTooltip(
      {
        model: 'm',
        api_equiv_usd: 0.01,
        vendor_cost: 0.009,
        vendor_cost_unit: 'EUR',
        vendor_cost_method: 'learned',
      },
      t,
    );
    expect(s).toContain('API-equivalent: $ 0.0100');
    expect(s).toContain(t.vendorCostMethodLearned);
  });
  it('shows only the API-equivalent for a none row that has one (subscription)', () => {
    const s = vendorCostTooltip(
      { model: 'm', api_equiv_usd: 0.01, vendor_cost_method: 'none' },
      messages.en,
    );
    expect(s).toBe('API-equivalent: $ 0.0100');
  });
  it('explains an unpriced vendor row', () => {
    expect(vendorCostTooltip({ model: 'gpt-x', vendor_cost_method: 'none' }, t)).toBe(
      'No price for model gpt-x — add an override in the system settings',
    );
    expect(vendorCostTooltip({ model: 'gpt-x', vendor_cost_method: 'none' }, messages.de)).toBe(
      'Kein Preis für Modell gpt-x — Override in den Systemeinstellungen anlegen',
    );
  });
});

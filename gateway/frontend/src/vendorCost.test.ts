// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { messages } from './i18n';
import {
  combinedCostEur,
  compareCostTooltip,
  formatCombinedCost,
  formatCompareCost,
  formatReportCost,
  isCreditPlan,
  vendorCostTooltip,
} from './vendorCost';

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

describe('vendorCostTooltip factor and evidence', () => {
  const base = { model: 'm', api_equiv_usd: 0.01, vendor_cost: 0.009, vendor_cost_unit: 'EUR' };
  it('shows the learned factor with its evidence', () => {
    const s = vendorCostTooltip(
      {
        ...base,
        vendor_cost_method: 'learned',
        vendor_cost_factor: 2.5,
        vendor_cost_evidence_usd: 12.5,
      },
      messages.en,
    );
    expect(s).toContain('Factor 2.5 (learned from $12.50 of use)');
    const de = vendorCostTooltip(
      {
        ...base,
        vendor_cost_method: 'fallback_learned',
        vendor_cost_factor: 2.5,
        vendor_cost_evidence_usd: 12.5,
      },
      messages.de,
    );
    expect(de).toContain('Faktor 2.5 (aus 12.50 $ Nutzung gelernt)');
  });
  it('shows only the factor for a manual row', () => {
    const s = vendorCostTooltip(
      {
        ...base,
        vendor_cost_method: 'manual',
        vendor_cost_factor: 3,
        vendor_cost_evidence_usd: null,
      },
      messages.en,
    );
    expect(s).toContain('Factor 3');
    expect(s).not.toContain('learned from');
  });
  it('shows no factor for a list price row or a missing factor', () => {
    expect(
      vendorCostTooltip(
        { ...base, vendor_cost_method: 'api_price', vendor_cost_factor: 2 },
        messages.en,
      ),
    ).not.toContain('Factor');
    expect(
      vendorCostTooltip({ ...base, vendor_cost_method: 'learned' }, messages.en),
    ).not.toContain('Factor');
  });
});

describe('formatReportCost', () => {
  it('formats EUR, marks an estimate and keeps unconvertible USD separate', () => {
    expect(formatReportCost({ cost: 1.5, cost_unit: 'EUR', estimated: true })).toBe('≈ € 1.5000');
    expect(
      formatReportCost({ cost: 1.5, cost_unit: 'EUR', cost_usd_extra: 2, estimated: false }),
    ).toBe('€ 1.5000 + $ 2.0000');
    expect(formatReportCost({ cost: 3, cost_unit: 'USD', estimated: false })).toBe('$ 3.0000');
  });
  it('is an em dash when nothing is priced', () => {
    expect(formatReportCost({ cost: 0, cost_unit: '', estimated: true })).toBe('—');
  });
});

describe('isCreditPlan', () => {
  it('detects a spend control in credits', () => {
    expect(isCreditPlan({ spend_unit: 'credit' })).toBe(true);
    expect(isCreditPlan({ spend_unit: 'Credits' })).toBe(true);
    expect(isCreditPlan({ spend_unit: 'USD' })).toBe(false);
    expect(isCreditPlan(undefined)).toBe(false);
  });
});

describe('formatCompareCost', () => {
  it('converts USD with the EUR factor and keeps USD without one', () => {
    expect(formatCompareCost(0.5, false, 'eur', 2)).toBe('€ 0.2500');
    expect(formatCompareCost(0.5, false, 'usd', 2)).toBe('$ 0.5000');
    expect(formatCompareCost(0.5, false, 'eur', 0)).toBe('$ 0.5000');
  });
  it('shows a real zero as a zero amount, not as no value', () => {
    expect(formatCompareCost(0, false, 'eur_cent', 2)).toBe('0.0000 ct');
    expect(formatCompareCost(0, false, 'eur', 2)).toBe('€ 0.0000');
    expect(formatCompareCost(0, false, 'usd', 2)).toBe('$ 0.0000');
    expect(formatCompareCost(0, false, 'usd_cent', 2)).toBe('0.0000 US-ct');
    expect(formatCompareCost(0, false, 'eur', 0)).toBe('$ 0.0000');
    expect(formatCompareCost(0, true, 'eur_cent', 2)).toBe('≈ 0.0000 ct');
  });
  it('marks an estimate and shows an em dash for no value', () => {
    expect(formatCompareCost(0.5, true, 'eur', 0)).toBe('≈ $ 0.5000');
    expect(formatCompareCost(undefined, true, 'eur', 2)).toBe('—');
    expect(formatCompareCost(null, false, 'eur', 2)).toBe('—');
  });
});

describe('compareCostTooltip', () => {
  const model = {
    id: 'm',
    has_cache_read: true,
    has_cache_write: false,
    input_per_mtok: 3,
    output_per_mtok: 15,
    cache_read_per_mtok: 0.075,
    cache_write_per_mtok: 3,
  };
  it('lists the model, the four prices and the price note', () => {
    const t = messages.en;
    expect(compareCostTooltip(t, 'm', model, false).split('\n')).toEqual([
      'm',
      'Input: $ 3.00',
      'Output: $ 15.00',
      'Cache read: $ 0.075',
      'Cache write: $ 3.00',
      'Prices per 1M tokens from the price table',
    ]);
  });
  it('adds the estimate note, and omits prices for an unknown model', () => {
    const t = messages.de;
    expect(compareCostTooltip(t, 'm', undefined, true).split('\n')).toEqual([
      'm',
      'Preise pro 1 Mio. Token aus der Preistabelle',
      'Cache-Aufteilung aus der Sitzung geschätzt',
    ]);
  });
});

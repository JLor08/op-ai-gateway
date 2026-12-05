// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { formatCost, formatUsd, type CurrencyUnit } from './currency';
import type { Translation } from './components/shared/types';

type CostRow = {
  model?: string;
  cost_eur?: number;
  api_equiv_usd?: number | null;
  vendor_cost?: number | null;
  vendor_cost_unit?: string;
  vendor_cost_method?: string;
};

// Methods whose vendor cost is an estimate, shown with an "≈" prefix.
const ESTIMATED_METHODS = new Set(['learned', 'fallback_learned', 'manual']);

function vendorEur(vendorCost?: number | null, vendorUnit?: string): number {
  return vendorCost && vendorUnit !== 'USD' ? vendorCost : 0;
}

// Energy cost plus a EUR vendor cost. A USD vendor cost is not convertible here
// (it is shown separately), so it contributes nothing to the EUR sum.
export function combinedCostEur(
  energyEur: number | undefined,
  vendorCost?: number | null,
  vendorUnit?: string,
): number {
  return (energyEur ?? 0) + vendorEur(vendorCost, vendorUnit);
}

// Joins a EUR-side and a USD-side figure; either may be the em dash.
export function joinCostParts(eur: string, usd: string): string {
  if (usd === '—') return eur;
  if (eur === '—') return usd;
  return `${eur} + ${usd}`;
}

// The one cost cell: energy + EUR vendor cost in the chosen unit, plus a USD
// vendor cost rendered with formatUsd; "≈ " marks an estimated vendor price.
export function formatCombinedCost(
  row: Pick<CostRow, 'cost_eur' | 'vendor_cost' | 'vendor_cost_unit' | 'vendor_cost_method'>,
  unit: CurrencyUnit,
  factor: number,
): string {
  const eur = formatCost(
    combinedCostEur(row.cost_eur, row.vendor_cost, row.vendor_cost_unit),
    unit,
    factor,
  );
  const usd = row.vendor_cost_unit === 'USD' ? formatUsd(row.vendor_cost ?? undefined) : '—';
  const out = joinCostParts(eur, usd);
  if (out !== '—' && ESTIMATED_METHODS.has(row.vendor_cost_method ?? '')) return `≈ ${out}`;
  return out;
}

function methodLabel(method: string, t: Translation): string {
  switch (method) {
    case 'api_price':
      return t.vendorCostMethodApiPrice;
    case 'learned':
      return t.vendorCostMethodLearned;
    case 'fallback_learned':
      return t.vendorCostMethodFallbackLearned;
    case 'manual':
      return t.vendorCostMethodManual;
    default:
      return method;
  }
}

// Tooltip for a vendor row's cost cell; undefined for non-vendor rows.
export function vendorCostTooltip(row: CostRow, t: Translation): string | undefined {
  const method = row.vendor_cost_method;
  if (!method) return undefined;
  // 'none' with an API-equivalent is a subscription row (priced model, no
  // per-request cost): API-equivalent only. Without one the model has no price.
  if (method === 'none' && row.api_equiv_usd == null) {
    return t.vendorCostUnpriced(row.model ?? '');
  }
  if (method === 'none') return t.vendorCostApiEquiv(formatUsd(row.api_equiv_usd ?? undefined));
  const parts = [
    t.vendorCostApiEquiv(formatUsd(row.api_equiv_usd ?? undefined)),
    methodLabel(method, t),
  ];
  return parts.join(' · ');
}

// Tooltip for an aggregate cost (group row / stat tile): energy vs providers,
// plus how many vendor requests were left out for lack of a price. Undefined
// when there is nothing vendor-related to explain.
export function aggregateCostTooltip(
  t: Translation,
  agg: {
    energyEur?: number;
    vendorEur?: number;
    vendorUsd?: number;
    unpriced?: number;
  },
  unit: CurrencyUnit,
  factor: number,
): string | undefined {
  const vendorEur = agg.vendorEur ?? 0;
  const vendorUsd = agg.vendorUsd ?? 0;
  const unpriced = agg.unpriced ?? 0;
  if (vendorEur <= 0 && vendorUsd <= 0 && unpriced <= 0) return undefined;
  const lines: string[] = [];
  if (vendorEur > 0 || vendorUsd > 0) {
    const providers = joinCostParts(formatCost(vendorEur, unit, factor), formatUsd(vendorUsd));
    lines.push(t.activityCostBreakdown(formatCost(agg.energyEur, unit, factor), providers));
  }
  if (unpriced > 0) lines.push(t.vendorUnpricedNote(unpriced));
  return lines.join('\n');
}

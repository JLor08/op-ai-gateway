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
  if (method === 'none') return t.vendorCostUnpriced(row.model ?? '');
  const parts = [
    t.vendorCostApiEquiv(formatUsd(row.api_equiv_usd ?? undefined)),
    methodLabel(method, t),
  ];
  return parts.join(' · ');
}

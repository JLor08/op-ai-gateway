// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { formatCost, formatUsd, type CurrencyUnit } from './currency';
import type { Translation } from './components/shared/types';
import type { CompareModel } from './api';

type CostRow = {
  model?: string;
  cost_eur?: number;
  api_equiv_usd?: number | null;
  vendor_cost?: number | null;
  vendor_cost_unit?: string;
  vendor_cost_method?: string;
  vendor_cost_factor?: number | null;
  vendor_cost_evidence_usd?: number | null;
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

// Prefixes "≈ " to a cost that holds an estimate; the em dash stays as it is.
export function markEstimate(text: string, estimated: boolean | undefined): string {
  return estimated && text !== '—' ? `≈ ${text}` : text;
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
  return markEstimate(joinCostParts(eur, usd), ESTIMATED_METHODS.has(row.vendor_cost_method ?? ''));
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
  const factor = factorLabel(row, method, t);
  if (factor) parts.push(factor);
  return parts.join(' · ');
}

// "Factor 2.5 (learned from $12.50 of use)" for an estimated row; a manual factor
// has no evidence and shows the factor only. Undefined for a list-price row or when
// the backend sent no factor.
function factorLabel(row: CostRow, method: string, t: Translation): string | undefined {
  if (!ESTIMATED_METHODS.has(method) || row.vendor_cost_factor == null) return undefined;
  const factor = String(Number(row.vendor_cost_factor.toPrecision(4)));
  const evidence = row.vendor_cost_evidence_usd;
  if (method === 'manual' || evidence == null) return t.vendorCostFactor(factor);
  return t.vendorCostFactorLearned(factor, evidence.toFixed(2));
}

type ReportFigures = {
  cost: number;
  cost_unit: string;
  cost_usd_extra?: number;
  estimated: boolean;
};

// A cost-report cost: the amount in its own unit ("EUR" or "USD"), a USD part that
// could not be converted as a separate "+ $ x" (never summed into EUR), "≈ " for a
// subscription share, and "—" when nothing is priced.
export function formatReportCost(fig: ReportFigures): string {
  const main = formatReportMoney(fig.cost, fig.cost_unit);
  return markEstimate(joinCostParts(main, formatUsd(fig.cost_usd_extra)), fig.estimated);
}

// A money amount of the report's window and credit lines, in its own currency;
// the em dash for no currency.
export function formatReportMoney(amount: number, currency: string): string {
  if (currency === 'EUR') return formatCost(amount, 'eur', 1);
  if (currency === 'USD') return formatUsd(amount);
  return '—';
}

// Whether the account's usage snapshot is a credit plan (a spend control counted in
// credits): its manual price factor is then credits per $1, not window-% per $1.
export function isCreditPlan(usage: { spend_unit: string } | null | undefined): boolean {
  return (usage?.spend_unit ?? '').toLowerCase().startsWith('credit');
}

// Tooltip for an aggregate cost (group row / stat tile): energy vs providers
// ("≈" only when the provider part holds a subscription share), plus how many
// vendor requests were left out for lack of a price. Undefined when there is
// nothing vendor-related to explain.
export function aggregateCostTooltip(
  t: Translation,
  agg: {
    energyEur?: number;
    vendorEur?: number;
    vendorUsd?: number;
    unpriced?: number;
    estimated?: boolean;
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
    const providers = markEstimate(
      joinCostParts(formatCost(vendorEur, unit, factor), formatUsd(vendorUsd)),
      agg.estimated,
    );
    lines.push(t.activityCostBreakdown(formatCost(agg.energyEur, unit, factor), providers));
  }
  if (unpriced > 0) lines.push(t.vendorUnpricedNote(unpriced));
  return lines.join('\n');
}

// "2026-12" (or a "2026-12-01" period start) -> "December 2026" in the browser's
// language; the month alone when `withYear` is false.
export function monthLabel(yearMonth: string, withYear = true): string {
  const [year, mon] = yearMonth.split('-').map(Number);
  if (!year || !mon) return yearMonth;
  return new Date(year, mon - 1, 1).toLocaleDateString(undefined, {
    month: 'long',
    ...(withYear ? { year: 'numeric' as const } : {}),
  });
}

// A zero amount in the cost unit (USD without a factor), same 4-decimal convention.
function formatZero(unit: CurrencyUnit, factor: number): string {
  const v = (0).toFixed(4);
  if (factor <= 0) return `$ ${v}`;
  if (unit === 'eur') return `€ ${v}`;
  if (unit === 'usd') return `$ ${v}`;
  return unit === 'eur_cent' ? `${v} ct` : `${v} US-ct`;
}

function formatNonZero(usd: number, unit: CurrencyUnit, factor: number): string {
  return factor > 0 ? formatCost(usd / factor, unit, factor) : formatUsd(usd);
}

// A compare cost (USD at the compare model's API price) in the chosen unit: the
// USD figure is converted by the EUR factor when there is one, else shown as
// USD. "≈ " marks a simulated cache split; "—" when the row or group has none.
export function formatCompareCost(
  usd: number | null | undefined,
  estimated: boolean | undefined,
  unit: CurrencyUnit,
  factor: number,
): string {
  if (usd == null) return '—';
  // formatCost/formatUsd show a falsy amount as "—", which here would read as
  // "no value": a real zero is a zero amount in the unit.
  const text = usd === 0 ? formatZero(unit, factor) : formatNonZero(usd, unit, factor);
  return markEstimate(text, estimated);
}

// A USD price per 1M tokens: at least two and at most four decimals.
function formatPriceUsd(price: number): string {
  return `$ ${price.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 4 })}`;
}

// Tooltip of a compare-cost cell: the model, its four per-1M prices (when the
// price table entry is known), where they come from, and the estimate note.
export function compareCostTooltip(
  t: Translation,
  modelId: string,
  model: CompareModel | undefined,
  estimated: boolean | undefined,
): string {
  const lines = [modelId];
  if (model) {
    lines.push(
      `${t.compareCostInput}: ${formatPriceUsd(model.input_per_mtok)}`,
      `${t.compareCostOutput}: ${formatPriceUsd(model.output_per_mtok)}`,
      `${t.compareCostCacheRead}: ${formatPriceUsd(model.cache_read_per_mtok)}`,
      `${t.compareCostCacheWrite}: ${formatPriceUsd(model.cache_write_per_mtok)}`,
    );
  }
  lines.push(t.compareCostPriceNote);
  if (estimated) lines.push(t.compareCostEstimatedNote);
  return lines.join('\n');
}

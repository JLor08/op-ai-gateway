// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import {
  Alert,
  Box,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  ToggleButton,
  ToggleButtonGroup,
  Tooltip,
  Typography,
} from '@mui/material';
import type {
  VendorAccount,
  VendorCostBreakdownEntry,
  VendorCostFigures,
  VendorCostPeriod,
  VendorCostReport,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { useLatestFetch } from './shared/useLatestFetch';
import { formatReportCost, formatReportMoney, monthLabel } from '../vendorCost';

type By = 'model' | 'user';

const DAY_MS = 24 * 60 * 60 * 1000;
// How far back each period grain looks: a month of days, a quarter of weeks, a
// year of months. The backend snaps the range to whole local days.
const RANGE_DAYS: Record<VendorCostPeriod, number> = { day: 30, week: 90, month: 365 };

function dateLabel(iso: string): string {
  const parsed = new Date(iso);
  return Number.isNaN(parsed.getTime()) ? iso : parsed.toLocaleDateString();
}

// A month row starts on the 1st: "2026-12"; a day or week row names its first day.
function periodLabel(period: VendorCostPeriod, start: string): string {
  return period === 'month' ? start.slice(0, 7) : start;
}

function entryLabel(t: Translation, entry: VendorCostBreakdownEntry): string {
  const short = entry.key.slice(0, 8);
  if (entry.deleted) {
    return entry.kind === 'service'
      ? t.vendorCostsDeletedService(short)
      : t.vendorCostsDeletedUser(short);
  }
  if (entry.kind === 'user' && entry.key === '') return t.vendorCostsNoUser;
  return entry.label || entry.key;
}

// The tooltip of an estimated figure names the estimate; unpriced requests add their
// own line.
function CostCell({ t, fig }: Readonly<{ t: Translation; fig: VendorCostFigures }>) {
  const text = formatReportCost(fig);
  const lines = [
    ...(fig.estimated && text !== '—' ? [t.vendorCostsEstimateNote] : []),
    ...(fig.unpriced_requests > 0 ? [t.vendorUnpricedNote(fig.unpriced_requests)] : []),
  ];
  if (lines.length === 0) return <>{text}</>;
  return (
    <Tooltip title={lines.join('\n')}>
      <Box component="span">{text}</Box>
    </Tooltip>
  );
}

function FiguresCells({ t, fig }: Readonly<{ t: Translation; fig: VendorCostFigures }>) {
  return (
    <>
      <TableCell align="right">{fig.requests}</TableCell>
      <TableCell align="right">
        {fig.api_equiv_usd > 0 ? `$ ${fig.api_equiv_usd.toFixed(4)}` : '—'}
      </TableCell>
      <TableCell align="right">
        <CostCell t={t} fig={fig} />
      </TableCell>
    </>
  );
}

function ControlLines({ t, report }: Readonly<{ t: Translation; report: VendorCostReport }>) {
  const { subscription, windows, credits } = report;
  if (!subscription && !windows?.length && !credits) return null;
  return (
    <Box sx={{ display: 'grid', gap: 0.5, mb: 2 }}>
      {subscription && (
        <Typography variant="body2">
          {subscription.ratio > 0
            ? t.vendorCostsSubscriptionLine(
                monthLabel(subscription.month),
                subscription.api_equiv_usd.toFixed(2),
                formatReportMoney(subscription.monthly_price, subscription.currency),
                subscription.ratio.toFixed(1),
              )
            : t.vendorCostsSubscriptionLineNoRatio(
                monthLabel(subscription.month),
                subscription.api_equiv_usd.toFixed(2),
                formatReportMoney(subscription.monthly_price, subscription.currency),
              )}
        </Typography>
      )}
      {windows?.map((w) => (
        <Tooltip key={w.reset_at} title={t.vendorCostsEstimateNote}>
          <Typography variant="body2">
            {t.vendorCostsWindowLine(
              dateLabel(w.reset_at),
              String(Number(w.observed_pct_rise.toFixed(1))),
              formatReportMoney(w.observed_cost, w.currency),
              formatReportMoney(w.gateway_cost, w.currency),
            )}
          </Typography>
        </Tooltip>
      ))}
      {credits && (
        <Tooltip title={t.vendorCostsEstimateNote}>
          <Typography variant="body2">
            {t.vendorCostsCreditsLine(
              dateLabel(credits.period_end),
              credits.used,
              credits.limit,
              formatReportMoney(credits.cost, credits.currency),
            )}
          </Typography>
        </Tooltip>
      )}
    </Box>
  );
}

function hasEstimate(report: VendorCostReport): boolean {
  return (
    report.rows.some((r) => r.estimated) ||
    (report.breakdown ?? []).some((b) => b.estimated) ||
    report.subscription !== undefined ||
    (report.windows?.length ?? 0) > 0 ||
    report.credits !== undefined
  );
}

/**
 * The "Costs" panel of a vendor account's detail view: the account-wide cost report
 * over all requests the account served (GET .../costs) per day, week or month,
 * optionally broken down by model or by user, with the subscription's month value,
 * the usage-window control figures and a credit plan's period total when it has them.
 *
 * Mounted only for a viewer who may operate the account (a member gets 403). Totals
 * only: nothing here names a request or a time. A subscription-derived figure is an
 * estimate and carries "≈"; USD that could not be converted is shown apart ("+ $ x"),
 * never summed into EUR.
 */
export function VendorAccountCostsPanel({
  t,
  api,
  accountId,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'getVendorAccountCosts'>;
  accountId: VendorAccount['id'];
}>) {
  const [period, setPeriod] = useState<VendorCostPeriod>('day');
  const [by, setBy] = useState<By | null>(null);
  const { data: report, error } = useLatestFetch(() => {
    const to = new Date();
    const from = new Date(to.getTime() - RANGE_DAYS[period] * DAY_MS);
    return api.getVendorAccountCosts(accountId, {
      period,
      from: from.toISOString(),
      to: to.toISOString(),
      ...(by ? { by } : {}),
      // Minutes east of UTC at `to`; getTimezoneOffset counts west.
      tzOffset: -to.getTimezoneOffset(),
    });
  }, [api, accountId, period, by]);

  return (
    <Box sx={{ mt: 3 }}>
      <Panel
        titleId="vendor-account-costs-heading"
        title={t.vendorCostsTitle}
        actions={
          <Box sx={{ display: 'flex', gap: 1.5, flexWrap: 'wrap', justifyContent: 'flex-end' }}>
            <ToggleButtonGroup
              exclusive
              size="small"
              aria-label={t.vendorCostsPeriodLabel}
              value={period}
              onChange={(_event, next: VendorCostPeriod | null) => {
                if (next !== null) setPeriod(next);
              }}
            >
              <ToggleButton value="day">{t.vendorCostsPeriodDay}</ToggleButton>
              <ToggleButton value="week">{t.vendorCostsPeriodWeek}</ToggleButton>
              <ToggleButton value="month">{t.vendorCostsPeriodMonth}</ToggleButton>
            </ToggleButtonGroup>
            <ToggleButtonGroup
              exclusive
              size="small"
              aria-label={t.vendorCostsBreakdownLabel}
              value={by}
              onChange={(_event, next: By | null) => setBy(next)}
            >
              <ToggleButton value="model">{t.vendorCostsByModel}</ToggleButton>
              <ToggleButton value="user">{t.vendorCostsByUser}</ToggleButton>
            </ToggleButtonGroup>
          </Box>
        }
      >
        {error !== null && <Alert severity="error">{formatPortalError(error, t)}</Alert>}
        {report !== null && (
          <>
            <ControlLines t={t} report={report} />
            {report.rows.length === 0 ? (
              <Typography color="text.secondary">{t.vendorCostsEmpty}</Typography>
            ) : (
              <TableContainer>
                <Table size="small">
                  <TableHead>
                    <TableRow>
                      <TableCell>{t.vendorCostsColPeriod}</TableCell>
                      <TableCell align="right">{t.vendorCostsColRequests}</TableCell>
                      <TableCell align="right">{t.vendorCostsColApiEquiv}</TableCell>
                      <TableCell align="right">{t.vendorCostsColCost}</TableCell>
                    </TableRow>
                  </TableHead>
                  <TableBody>
                    {report.rows.map((row) => (
                      <TableRow key={row.period_start}>
                        <TableCell>{periodLabel(period, row.period_start)}</TableCell>
                        <FiguresCells t={t} fig={row} />
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </TableContainer>
            )}
            {report.breakdown && report.breakdown.length > 0 && (
              <TableContainer sx={{ mt: 2 }}>
                <Table size="small">
                  <TableHead>
                    <TableRow>
                      <TableCell>
                        {by === 'user' ? t.vendorCostsColUser : t.vendorCostsColModel}
                      </TableCell>
                      <TableCell align="right">{t.vendorCostsColRequests}</TableCell>
                      <TableCell align="right">{t.vendorCostsColApiEquiv}</TableCell>
                      <TableCell align="right">{t.vendorCostsColCost}</TableCell>
                    </TableRow>
                  </TableHead>
                  <TableBody>
                    {report.breakdown.map((entry) => (
                      <TableRow key={`${entry.kind}:${entry.key}`}>
                        <TableCell sx={{ overflowWrap: 'anywhere' }}>
                          {entryLabel(t, entry)}
                        </TableCell>
                        <FiguresCells t={t} fig={entry} />
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </TableContainer>
            )}
            {hasEstimate(report) && (
              <Typography
                variant="caption"
                color="text.secondary"
                sx={{ display: 'block', mt: 1.5 }}
              >
                {t.vendorCostsEstimateNote}
              </Typography>
            )}
          </>
        )}
      </Panel>
    </Box>
  );
}

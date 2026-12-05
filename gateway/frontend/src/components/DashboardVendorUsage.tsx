// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Paper, Typography } from '@mui/material';
import type { VendorAccount } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { Panel } from './shared/Panel';
import { StatusChip } from './shared/StatusChip';
import { usePolledFetch } from './shared/usePolledFetch';
import { vendorLabel } from './shared/vendorLabel';
import { vendorStatusBadge, vendorStatusLabel } from './shared/vendorStatus';
import { VendorAccountUsageRows, visibleUsageRows } from './VendorAccountUsageRows';
import { vendorAccountAccess } from './shared/vendorAccountAccess';
import { VendorLimitAlertLine, vendorLimitAlertLevel } from './DashboardVendorLimitAlert';
import { formatReportCost, monthLabel } from '../vendorCost';

// How often the stored snapshots are re-read while the dashboard is open. The list
// read is a database read of what the gateway already learned from the requests it
// served; it never reaches the vendor, so a minute is gentle and keeps the figures
// and the countdowns from going stale on a dashboard left open.
const USAGE_POLL_MS = 60_000;

/**
 * Whether an account can have limits worth listing: an api-key account, or a
 * subscription that is connected. A subscription that was never connected (or whose
 * tokens were removed) has nothing to report, whatever stale snapshot it may carry.
 */
function canReportUsage(account: VendorAccount): boolean {
  return account.auth_type === 'api_key' || account.subscription_connected;
}

/**
 * The card's "December: ≈ EUR 5.00 · API-equivalent $12.50" line: this month's cost
 * report of an account the viewer may operate (the owner, a co-manager of a shared
 * account; the backend answers anyone else 403, so nobody else is asked). It is
 * polled on the same one-minute cadence as the list and is auxiliary: while it is
 * unread, failed or empty the line is simply absent.
 */
function MonthCostLine({
  t,
  api,
  accountId,
}: Readonly<{ t: Translation; api: Pick<PortalApi, 'getVendorAccountCosts'>; accountId: string }>) {
  const { data } = usePolledFetch(
    // async: a rejected or missing call is a rejected promise, never a throw.
    async () => {
      const now = new Date();
      return api.getVendorAccountCosts(accountId, {
        period: 'month',
        from: new Date(now.getFullYear(), now.getMonth(), 1).toISOString(),
        to: now.toISOString(),
        // Minutes east of UTC at `to`; getTimezoneOffset counts west.
        tzOffset: -now.getTimezoneOffset(),
      });
    },
    [api, accountId],
    { intervalMs: USAGE_POLL_MS, live: true },
  );
  const row = data?.rows.at(-1);
  if (!row) return null;
  const cost = formatReportCost(row);
  if (cost === '—' && row.api_equiv_usd <= 0) return null;
  // Named from the report itself (its month, else the row's period start), not from
  // the render time, so the label always matches the figures beside it.
  const month = monthLabel(data?.subscription?.month ?? row.period_start.slice(0, 7), false);
  return (
    <Typography variant="body2" color="text.secondary">
      {t.vendorCostMonthLine(month, cost, row.api_equiv_usd.toFixed(2))}
    </Typography>
  );
}

function UsageCard({
  t,
  api,
  account,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'getVendorAccountCosts'>;
  account: VendorAccount;
}>) {
  // Operate rights only (viewerIsAdmin does not affect them).
  const canSeeCosts = vendorAccountAccess(account, false).canOperate;
  const headingId = `dashboard-vendor-usage-${account.id}`;
  return (
    <Paper
      component="li"
      variant="outlined"
      aria-labelledby={headingId}
      sx={{ p: 2, display: 'grid', gap: 1.5, alignContent: 'start', listStyle: 'none' }}
    >
      <Box>
        <Box
          sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 1 }}
        >
          <Typography
            component="h3"
            id={headingId}
            variant="subtitle1"
            sx={{ fontWeight: 600, overflowWrap: 'anywhere' }}
          >
            {account.name}
          </Typography>
          {account.status !== 'active' && (
            <StatusChip
              status={vendorStatusBadge(account.status)}
              label={vendorStatusLabel(t, account.status)}
            />
          )}
        </Box>
        <Typography variant="body2" color="text.secondary">
          {vendorLabel(t, account.vendor)}
        </Typography>
      </Box>
      {account.usage && <VendorAccountUsageRows t={t} usage={account.usage} dense />}
      {canSeeCosts && <MonthCostLine t={t} api={api} accountId={account.id} />}
    </Paper>
  );
}

/**
 * The dashboard's "Anbieter -- Nutzung & Limits" section: one compact card per
 * vendor account that has limits to show (VendorAccountUsageRows, dense), so the
 * user sees at a glance how full each of their accounts is without opening it.
 *
 * It reads the vendor-accounts LIST, whose rows carry the usage snapshot the
 * gateway has stored; it never asks a vendor (no refresh call), so it is cheap and
 * safe to poll. An account appears only when it can report usage (canReportUsage)
 * and has at least one visible row (visibleUsageRows): a Business account shows
 * just its credit row, and one with no snapshot yet is left out rather than drawn
 * as an empty card. With no such account -- or before the first read, or when the
 * read fails -- the section renders nothing at all: the dashboard keeps its
 * metrics and routes, and the per-account detail view carries the empty state.
 *
 * Mount it only when the vendor-accounts feature is on: it fetches as soon as it
 * mounts, and the parent (Dashboard) is what keeps a disabled feature from ever
 * making the call.
 */
export function DashboardVendorUsage({
  t,
  api,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'vendorAccounts' | 'getVendorAccountCosts' | 'myVendorLimits'>;
}>) {
  const { data } = usePolledFetch(() => api.vendorAccounts(), [api], {
    intervalMs: USAGE_POLL_MS,
    live: true,
  });
  // The vendor cost limits that apply to the viewer: auxiliary, so a failed or
  // missing read just leaves the warning line out.
  const { data: readings } = usePolledFetch(
    // async: a rejected or missing call is a rejected promise, never a throw.
    async () => api.myVendorLimits(),
    [api],
    { intervalMs: USAGE_POLL_MS, live: true },
  );
  const alertLevel = vendorLimitAlertLevel(readings ?? []);
  const accounts = (data?.data ?? []).filter(
    (account) => canReportUsage(account) && visibleUsageRows(account.usage).length > 0,
  );
  if (accounts.length === 0 && !alertLevel) return null;
  return (
    <Box sx={{ mb: 3.5 }}>
      <Panel titleId="dashboard-vendor-usage-heading" title={t.dashboardVendorUsageTitle}>
        {alertLevel && <VendorLimitAlertLine t={t} level={alertLevel} />}
        <Box
          component="ul"
          sx={{
            display: 'grid',
            gridTemplateColumns: 'repeat(auto-fill, minmax(260px, 1fr))',
            gap: 2,
            m: 0,
            p: 0,
            listStyle: 'none',
          }}
        >
          {accounts.map((account) => (
            <UsageCard key={account.id} t={t} api={api} account={account} />
          ))}
        </Box>
      </Panel>
    </Box>
  );
}

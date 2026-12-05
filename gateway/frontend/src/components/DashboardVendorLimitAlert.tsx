// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Alert } from '@mui/material';
import type { VendorLimitReading } from '../api';
import type { Translation } from './shared/types';

export type VendorLimitAlertLevel = 'blocked' | 'warning' | 'unavailable';

/**
 * The worst status among the readings that calls for a line, else null: blocked, then
 * warning, then unavailable (a reading whose spend could not be read; its fail-open
 * "ok" status is never taken as one).
 */
export function vendorLimitAlertLevel(
  readings: readonly VendorLimitReading[],
): VendorLimitAlertLevel | null {
  const read = readings.filter((r) => !r.failed);
  if (read.some((r) => r.status === 'blocked')) return 'blocked';
  if (read.some((r) => r.status === 'warning')) return 'warning';
  if (read.length < readings.length) return 'unavailable';
  return null;
}

const ALERT_SEVERITY = { blocked: 'error', warning: 'warning', unavailable: 'info' } as const;

/**
 * The dashboard vendor card's limit line: one line when a vendor cost limit that
 * applies to the viewer is in its tolerance band ("reached, tolerance running") or
 * blocked ("exceeded, requests blocked"), blocked winning when both occur; otherwise,
 * when a limit's spend could not be read, that its status is unavailable.
 */
export function VendorLimitAlertLine({
  t,
  level,
}: Readonly<{ t: Translation; level: VendorLimitAlertLevel }>) {
  const text = {
    blocked: t.vendorLimitsDashboardBlocked,
    warning: t.vendorLimitsDashboardWarning,
    unavailable: t.vendorLimitsDashboardUnavailable,
  }[level];
  return (
    <Alert severity={ALERT_SEVERITY[level]} role="status">
      {text}
    </Alert>
  );
}

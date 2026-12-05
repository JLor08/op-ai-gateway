// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Alert } from '@mui/material';
import type { VendorLimitReading } from '../api';
import type { Translation } from './shared/types';

/** The worst status among the readings that calls for a warning line, else null. */
export function vendorLimitAlertLevel(
  readings: readonly VendorLimitReading[],
): 'blocked' | 'warning' | null {
  if (readings.some((r) => r.status === 'blocked')) return 'blocked';
  if (readings.some((r) => r.status === 'warning')) return 'warning';
  return null;
}

/**
 * The dashboard vendor card's limit warning: one line when a vendor cost limit that
 * applies to the viewer is in its tolerance band ("reached, tolerance running") or
 * blocked ("exceeded, requests blocked"); blocked wins when both occur.
 */
export function VendorLimitAlertLine({
  t,
  level,
}: Readonly<{ t: Translation; level: 'blocked' | 'warning' }>) {
  return (
    <Alert severity={level === 'blocked' ? 'error' : 'warning'} role="status">
      {level === 'blocked' ? t.vendorLimitsDashboardBlocked : t.vendorLimitsDashboardWarning}
    </Alert>
  );
}

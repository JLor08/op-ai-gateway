// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Typography } from '@mui/material';
import type { VendorLimitReading } from '../../api';
import type { BadgeStatus, Translation } from './types';
import { StatusChip } from './StatusChip';

// The display helpers of the vendor cost limit readings, shared by the limits
// editor, the account limits panel, the read-only account detail and the dashboard.

/** The reading's status label: ok / warning / blocked (an unknown one is shown as sent). */
export function vendorLimitStatusLabel(t: Translation, status: string): string {
  switch (status) {
    case 'ok':
      return t.vendorLimitStatusOk;
    case 'warning':
      return t.vendorLimitStatusWarning;
    case 'blocked':
      return t.vendorLimitStatusBlocked;
    default:
      return status;
  }
}

function vendorLimitBadge(status: string): BadgeStatus {
  if (status === 'ok') return 'active';
  if (status === 'warning') return 'watch';
  return 'error';
}

export function VendorLimitStatusChip({ t, status }: Readonly<{ t: Translation; status: string }>) {
  return <StatusChip status={vendorLimitBadge(status)} label={vendorLimitStatusLabel(t, status)} />;
}

/** "12.30 / 50.00 EUR" when the reading carries both figures, else null (hidden). */
export function vendorLimitFigures(t: Translation, r: VendorLimitReading): string | null {
  if (r.spend === undefined || r.amount === undefined) return null;
  return t.vendorLimitFigures(r.spend.toFixed(2), r.amount.toFixed(2), r.currency);
}

function resetText(t: Translation, reset: string): string | null {
  const date = new Date(reset);
  return Number.isNaN(date.getTime())
    ? null
    : t.vendorLimitResetLine(date.toLocaleDateString(undefined, { timeZone: 'UTC' }));
}

/**
 * One reading as a line: the figures (only when present), the status chip, the reset
 * date and the missing-conversion hint. A failed reading (the spend could not be read)
 * shows "status unavailable" instead of the chip: its status is the backend's
 * fail-open "ok", which says nothing about the spend.
 */
export function VendorLimitReadingLine({
  t,
  reading,
  label,
}: Readonly<{ t: Translation; reading: VendorLimitReading; label?: string }>) {
  const figures = reading.failed ? null : vendorLimitFigures(t, reading);
  const reset = resetText(t, reading.reset);
  return (
    <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, flexWrap: 'wrap' }}>
      {label && (
        <Typography variant="body2" sx={{ fontWeight: 600 }}>
          {label}
        </Typography>
      )}
      {figures && <Typography variant="body2">{figures}</Typography>}
      {reading.failed ? (
        <Typography variant="caption" color="text.secondary">
          {t.vendorLimitStatusUnavailable}
        </Typography>
      ) : (
        <VendorLimitStatusChip t={t} status={reading.status} />
      )}
      {reset && (
        <Typography variant="caption" color="text.secondary">
          {reset}
        </Typography>
      )}
      {reading.conversion_missing && (
        <Typography variant="caption" color="warning.main">
          {t.vendorLimitConversionMissing}
        </Typography>
      )}
    </Box>
  );
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import type { VendorAccount, VendorAccountLimits, VendorCostLimit } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { Field } from './shared/Field';
import { Panel } from './shared/Panel';
import { SelectField } from './shared/SelectField';
import { useLatestFetch } from './shared/useLatestFetch';
import { useToast } from './shared/ToastProvider';
import { VendorLimitReadingLine, VendorLimitStatusChip } from './shared/vendorLimit';

type Currency = 'EUR' | 'USD';
type Period = 'day' | 'week' | 'month';
// One scope's form: an empty amount means "no limit" (the scope is removed on save).
type ScopeForm = { amount: string; currency: Currency; period: Period; tolerance: string };
type FormState = { per_user: ScopeForm; total: ScopeForm };

const EMPTY_SCOPE: ScopeForm = { amount: '', currency: 'EUR', period: 'month', tolerance: '' };

function scopeFrom(limit: VendorCostLimit | null): ScopeForm {
  if (!limit) return EMPTY_SCOPE;
  return {
    amount: String(limit.amount),
    currency: limit.currency === 'USD' ? 'USD' : 'EUR',
    period: limit.period === 'day' || limit.period === 'week' ? limit.period : 'month',
    // The stored tolerance is always set on read; shown as it is.
    tolerance: limit.tolerance_pct === null ? '' : String(limit.tolerance_pct),
  };
}

function formFrom(limits: VendorAccountLimits): FormState {
  return { per_user: scopeFrom(limits.per_user), total: scopeFrom(limits.total) };
}

// A positive finite number from a form field; null when empty or not valid.
function positive(text: string): number | null {
  if (text.trim() === '') return null;
  const n = Number(text);
  return Number.isFinite(n) && n > 0 ? n : null;
}

// The wire limit of a scope: null (remove) for an empty amount, otherwise the
// amount, currency, period and the typed tolerance (blank = null = the default).
function limitOf(scope: ScopeForm): VendorCostLimit | null {
  const amount = positive(scope.amount);
  if (amount === null) return null;
  const tol = scope.tolerance.trim() === '' ? null : Number(scope.tolerance);
  return {
    amount,
    currency: scope.currency,
    period: scope.period,
    tolerance_pct: tol === null || Number.isNaN(tol) ? null : tol,
  };
}

function scopeInvalid(scope: ScopeForm): boolean {
  if (scope.amount.trim() !== '' && positive(scope.amount) === null) return true;
  if (scope.tolerance.trim() === '') return false;
  const tol = Number(scope.tolerance);
  return Number.isNaN(tol) || tol < 0 || tol > 100;
}

function ScopeRow({
  t,
  idBase,
  title,
  hint,
  scope,
  onChange,
}: Readonly<{
  t: Translation;
  idBase: string;
  title: string;
  // A warning shown next to the title (the per-user scope's missing conversion factor).
  hint?: string;
  scope: ScopeForm;
  onChange: (next: ScopeForm) => void;
}>) {
  return (
    <Box sx={{ display: 'grid', gap: 1 }}>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, flexWrap: 'wrap' }}>
        <Typography variant="body2" sx={{ fontWeight: 600 }}>
          {title}
        </Typography>
        {hint && (
          <Typography variant="caption" color="warning.main">
            {hint}
          </Typography>
        )}
      </Box>
      <Box sx={{ display: 'flex', gap: 1.5, flexWrap: 'wrap', alignItems: 'flex-start' }}>
        <Box sx={{ minWidth: 150 }}>
          <Field
            id={`${idBase}-amount`}
            label={t.vendorLimitAmountLabel}
            type="number"
            value={scope.amount}
            error={scope.amount !== '' && positive(scope.amount) === null}
            onChange={(e) => onChange({ ...scope, amount: e.target.value })}
            inputProps={{ min: 0, step: 'any' }}
          />
        </Box>
        <Box sx={{ minWidth: 100 }}>
          <SelectField
            id={`${idBase}-currency`}
            label={t.vendorLimitCurrencyLabel}
            value={scope.currency}
            onChange={(e) => onChange({ ...scope, currency: e.target.value as Currency })}
          >
            <option value="EUR">€</option>
            <option value="USD">$</option>
          </SelectField>
        </Box>
        <Box sx={{ minWidth: 140 }}>
          <SelectField
            id={`${idBase}-period`}
            label={t.limitPeriodLabel}
            value={scope.period}
            onChange={(e) => onChange({ ...scope, period: e.target.value as Period })}
          >
            <option value="day">{t.limitPeriodDay}</option>
            <option value="week">{t.limitPeriodWeek}</option>
            <option value="month">{t.limitPeriodMonth}</option>
          </SelectField>
        </Box>
        <Box sx={{ minWidth: 130 }}>
          <Field
            id={`${idBase}-tolerance`}
            label={t.vendorLimitToleranceLabel}
            type="number"
            value={scope.tolerance}
            onChange={(e) => onChange({ ...scope, tolerance: e.target.value })}
            inputProps={{ min: 0, max: 100, step: 'any', placeholder: '10' }}
          />
        </Box>
        <Button
          type="button"
          variant="outlined"
          color="inherit"
          disabled={scope.amount === ''}
          onClick={() => onChange(EMPTY_SCOPE)}
          aria-label={`${t.vendorLimitsRemove}: ${title}`}
          sx={{ mt: 0.5 }}
        >
          {t.vendorLimitsRemove}
        </Button>
      </Box>
    </Box>
  );
}

/**
 * The "Limits" panel of a vendor account's detail view: the owner's per-user cap
 * ("Pro Mitnutzer") and total cap ("Konto gesamt"), each an amount in EUR or USD per
 * day, week or month with a tolerance band, the current total against the total cap,
 * and per co-user the spend of the per-user cap's period with its status. When the
 * per-user cap's currency differs from cost on the account and no conversion factor is
 * set, that cost counts 0 against the cap; the per-user scope then shows the hint.
 *
 * Mounted only for a viewer who may operate the account (the backend answers a member
 * 403). The PUT replaces both scopes and answers the full view; a scope with an empty
 * amount (or removed with its button) is sent as null and deleted. A blank tolerance
 * is sent as null, which the backend stores as the default 10.
 */
export function VendorAccountLimitsPanel({
  t,
  api,
  accountId,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'getVendorAccountLimits' | 'setVendorAccountLimits'>;
  accountId: VendorAccount['id'];
}>) {
  const { showError } = useToast();
  const { data: loaded, error } = useLatestFetch(
    // async: a missing call is a rejected promise, never a throw.
    async () => api.getVendorAccountLimits(accountId),
    [api, accountId],
  );
  const [limits, setLimits] = useState<VendorAccountLimits | null>(null);
  const [form, setForm] = useState<FormState>({ per_user: EMPTY_SCOPE, total: EMPTY_SCOPE });
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!loaded) return;
    setLimits(loaded);
    setForm(formFrom(loaded));
  }, [loaded]);

  const canSave = !busy && !scopeInvalid(form.per_user) && !scopeInvalid(form.total);

  async function save() {
    setBusy(true);
    try {
      const next = await api.setVendorAccountLimits(accountId, {
        per_user: limitOf(form.per_user),
        total: limitOf(form.total),
      });
      setLimits(next);
      setForm(formFrom(next));
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Box sx={{ mt: 3 }}>
      <Panel
        titleId="vendor-account-limits-heading"
        title={t.vendorLimitsTitle}
        subtitle={t.vendorLimitsSubtitle}
      >
        {error !== null && <Alert severity="error">{formatPortalError(error, t)}</Alert>}
        {limits !== null && (
          <Box sx={{ display: 'grid', gap: 2.5 }}>
            <ScopeRow
              t={t}
              idBase="vendor-account-limits-per-user"
              title={t.vendorLimitsPerUser}
              hint={limits.per_user_conversion_missing ? t.vendorLimitConversionMissing : undefined}
              scope={form.per_user}
              onChange={(next) => setForm({ ...form, per_user: next })}
            />
            <ScopeRow
              t={t}
              idBase="vendor-account-limits-total"
              title={t.vendorLimitsTotal}
              scope={form.total}
              onChange={(next) => setForm({ ...form, total: next })}
            />
            <Box>
              <Button
                type="button"
                variant="contained"
                disabled={!canSave}
                onClick={() => void save()}
              >
                {t.vendorLimitsSave}
              </Button>
            </Box>
            {limits.total_reading && (
              <VendorLimitReadingLine
                t={t}
                reading={limits.total_reading}
                label={t.vendorLimitsTotal}
              />
            )}
            {limits.per_user && (
              <Box sx={{ display: 'grid', gap: 1 }}>
                <Typography variant="body2" sx={{ fontWeight: 600 }}>
                  {t.vendorLimitsUsersTitle}
                </Typography>
                {limits.users.length === 0 ? (
                  <Typography variant="body2" color="text.secondary">
                    {t.vendorLimitsNoUsers}
                  </Typography>
                ) : (
                  <Table size="small" aria-label={t.vendorLimitsUsersTitle}>
                    <TableHead>
                      <TableRow>
                        <TableCell>{t.vendorLimitsUserColumn}</TableCell>
                        <TableCell>{t.vendorLimitsSpendColumn}</TableCell>
                        <TableCell>{t.vendorLimitsStatusColumn}</TableCell>
                      </TableRow>
                    </TableHead>
                    <TableBody>
                      {limits.users.map((row) => (
                        <TableRow key={`${row.kind}:${row.key}`}>
                          <TableCell>
                            {row.deleted || row.label === ''
                              ? t.vendorLimitsDeletedUser
                              : row.label}
                          </TableCell>
                          <TableCell>
                            {t.vendorLimitFigures(
                              row.spend.toFixed(2),
                              limits.per_user?.amount.toFixed(2) ?? '',
                              row.currency,
                            )}
                          </TableCell>
                          <TableCell>
                            <VendorLimitStatusChip t={t} status={row.status} />
                          </TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                )}
              </Box>
            )}
          </Box>
        )}
      </Panel>
    </Box>
  );
}

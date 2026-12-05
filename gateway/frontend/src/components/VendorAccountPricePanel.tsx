// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Alert, Box, Button, FormControlLabel, FormHelperText, Switch } from '@mui/material';
import type { VendorAccount, VendorAccountPrice } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { Field } from './shared/Field';
import { Panel } from './shared/Panel';
import { SelectField } from './shared/SelectField';
import { useLatestFetch } from './shared/useLatestFetch';
import { useToast } from './shared/ToastProvider';

type Currency = 'EUR' | 'USD';
type FormState = { price: string; currency: Currency; factor: string };

const EMPTY_FORM: FormState = { price: '', currency: 'EUR', factor: '' };

function formFrom(price: VendorAccountPrice): FormState {
  const current = price.current;
  if (!current) return EMPTY_FORM;
  return {
    price: String(current.monthly_price),
    currency: current.currency === 'USD' ? 'USD' : 'EUR',
    factor: current.manual_factor == null ? '' : String(current.manual_factor),
  };
}

// A positive finite number from a form field; null when empty or not valid.
function positive(text: string): number | null {
  if (text.trim() === '') return null;
  const n = Number(text);
  return Number.isFinite(n) && n > 0 ? n : null;
}

/**
 * The "Subscription price" panel of a vendor account's detail view: the monthly price
 * (EUR or USD) the cost figures of a subscription account are derived from, an
 * optional fixed conversion factor, and the switch for the traffic-coupled usage
 * pull. The history is append-only on the backend, so every save appends an entry;
 * the form shows the entry in force now.
 *
 * Mounted only for a viewer who may operate the account (the backend answers a
 * member 403). `creditPlan` words the factor help for a credit-plan account (credits
 * per $1) instead of a window account (window-% per $1); `activePull` shows the pull
 * switch (only an account the gateway can actively ask has one). The switch needs a
 * stored price, and saving the first price turns it on (the backend does that).
 */
export function VendorAccountPricePanel({
  t,
  api,
  accountId,
  creditPlan,
  activePull,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'getVendorAccountPrice' | 'setVendorAccountPrice'>;
  accountId: VendorAccount['id'];
  creditPlan: boolean;
  activePull: boolean;
}>) {
  const { showError } = useToast();
  const { data: loaded, error } = useLatestFetch(
    () => api.getVendorAccountPrice(accountId),
    [api, accountId],
  );
  const [price, setPrice] = useState<VendorAccountPrice | null>(null);
  const [form, setForm] = useState<FormState>(EMPTY_FORM);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!loaded) return;
    setPrice(loaded);
    setForm(formFrom(loaded));
  }, [loaded]);

  const amount = positive(form.price);
  const factor = positive(form.factor);
  const factorInvalid = form.factor.trim() !== '' && factor === null;
  const canSave = amount !== null && !factorInvalid && !busy;

  async function save() {
    if (amount === null || factorInvalid) return;
    setBusy(true);
    try {
      const next = await api.setVendorAccountPrice(accountId, {
        monthly_price: amount,
        currency: form.currency,
        manual_factor: factor,
      });
      setPrice(next);
      setForm(formFrom(next));
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  // The switch re-sends the price in force (the endpoint is append-only and always
  // takes a price), not what is typed into the form but not saved yet.
  async function toggleAuto(enabled: boolean) {
    const current = price?.current;
    if (!current) return;
    setBusy(true);
    try {
      const next = await api.setVendorAccountPrice(accountId, {
        monthly_price: current.monthly_price,
        currency: current.currency === 'USD' ? 'USD' : 'EUR',
        manual_factor: current.manual_factor,
        auto_usage_refresh: enabled,
      });
      setPrice(next);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  const factorHelp = creditPlan ? t.vendorPriceFactorHelpCredits : t.vendorPriceFactorHelp;
  return (
    <Box sx={{ mt: 3 }}>
      <Panel titleId="vendor-account-price-heading" title={t.vendorPriceTitle}>
        {error !== null && <Alert severity="error">{formatPortalError(error, t)}</Alert>}
        {price !== null && (
          <Box sx={{ display: 'grid', gap: 2, maxWidth: 520 }}>
            <Box sx={{ display: 'grid', gridTemplateColumns: '1fr 120px', gap: 1.5 }}>
              <Field
                id="vendor-account-price-monthly"
                label={t.vendorPriceMonthly}
                type="number"
                value={form.price}
                onChange={(e) => setForm({ ...form, price: e.target.value })}
                inputProps={{ min: 0, step: 'any' }}
              />
              <SelectField
                id="vendor-account-price-currency"
                label={t.vendorPriceCurrency}
                value={form.currency}
                onChange={(e) => setForm({ ...form, currency: e.target.value as Currency })}
              >
                <option value="EUR">€</option>
                <option value="USD">$</option>
              </SelectField>
            </Box>
            {form.currency === 'USD' && !price.usd_convertible && (
              <Alert severity="info" role="status">
                {t.vendorPriceNoRateNote}
              </Alert>
            )}
            <Box>
              <Field
                id="vendor-account-price-factor"
                label={t.vendorPriceFactor}
                type="number"
                value={form.factor}
                error={factorInvalid}
                onChange={(e) => setForm({ ...form, factor: e.target.value })}
                inputProps={{ min: 0, step: 'any' }}
              />
              <FormHelperText sx={{ mx: 1.75 }}>{factorHelp}</FormHelperText>
            </Box>
            <Box>
              <Button
                type="button"
                variant="contained"
                disabled={!canSave}
                onClick={() => void save()}
              >
                {t.vendorPriceSave}
              </Button>
            </Box>
            {activePull && (
              <Box>
                <FormControlLabel
                  control={
                    <Switch
                      checked={price.auto_usage_refresh}
                      disabled={busy || price.current === null}
                      onChange={(e) => void toggleAuto(e.target.checked)}
                    />
                  }
                  label={t.vendorPriceAuto}
                />
                <FormHelperText sx={{ mx: 1.75 }}>{t.vendorPriceAutoHelp}</FormHelperText>
                {price.current === null && (
                  <FormHelperText sx={{ mx: 1.75 }}>{t.vendorPriceAutoFirstNote}</FormHelperText>
                )}
              </Box>
            )}
          </Box>
        )}
      </Panel>
    </Box>
  );
}

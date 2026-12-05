// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { VendorAccountPricePanel } from './VendorAccountPricePanel';
import { ToastProvider } from './shared/ToastProvider';
import { messages, type Locale } from '../i18n';
import type { PortalApi } from './shared/types';
import type { VendorAccountPrice } from '../api';

afterEach(cleanup);

function makePrice(overrides: Partial<VendorAccountPrice> = {}): VendorAccountPrice {
  return {
    current: null,
    history: [],
    usd_convertible: true,
    auto_usage_refresh: false,
    ...overrides,
  };
}

type PriceApi = Pick<PortalApi, 'getVendorAccountPrice' | 'setVendorAccountPrice'>;

function setup(
  locale: Locale,
  initial: VendorAccountPrice,
  props: { creditPlan?: boolean; activePull?: boolean } = {},
) {
  const getVendorAccountPrice = vi.fn<PortalApi['getVendorAccountPrice']>(async () => initial);
  const setVendorAccountPrice = vi.fn<PortalApi['setVendorAccountPrice']>(async (_id, input) => {
    // The switch-only form changes the switch and leaves the price as it is.
    if (!('monthly_price' in input)) {
      return { ...initial, auto_usage_refresh: input.auto_usage_refresh };
    }
    return {
      ...initial,
      current: {
        valid_from: '2026-12-05T00:00:00Z',
        monthly_price: input.monthly_price,
        currency: input.currency,
        manual_factor: input.manual_factor ?? null,
      },
      auto_usage_refresh: input.auto_usage_refresh ?? initial.auto_usage_refresh,
    };
  });
  const api = { getVendorAccountPrice, setVendorAccountPrice } as PriceApi;
  render(
    <ToastProvider>
      <VendorAccountPricePanel
        t={messages[locale]}
        api={api}
        accountId="va_1"
        creditPlan={props.creditPlan ?? false}
        activePull={props.activePull ?? true}
      />
    </ToastProvider>,
  );
  return { getVendorAccountPrice, setVendorAccountPrice };
}

async function chooseCurrency(label: string, option: string) {
  fireEvent.mouseDown(screen.getByLabelText(label));
  fireEvent.click(await screen.findByRole('option', { name: option }));
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  describe(`VendorAccountPricePanel [${locale}]`, () => {
    it('shows the title and saves a USD price without a factor', async () => {
      const { getVendorAccountPrice, setVendorAccountPrice } = setup(locale, makePrice());
      expect(
        await screen.findByRole('heading', { level: 2, name: t.vendorPriceTitle }),
      ).toBeTruthy();
      expect(getVendorAccountPrice).toHaveBeenCalledWith('va_1');

      fireEvent.change(await screen.findByLabelText(t.vendorPriceMonthly), {
        target: { value: '100' },
      });
      await chooseCurrency(t.vendorPriceCurrency, '$');
      fireEvent.click(screen.getByRole('button', { name: t.vendorPriceSave }));

      await waitFor(() =>
        expect(setVendorAccountPrice).toHaveBeenCalledWith('va_1', {
          monthly_price: 100,
          currency: 'USD',
          manual_factor: null,
        }),
      );
    });

    it('defaults to EUR and sends a typed factor', async () => {
      const { setVendorAccountPrice } = setup(locale, makePrice());
      fireEvent.change(await screen.findByLabelText(t.vendorPriceMonthly), {
        target: { value: '20' },
      });
      fireEvent.change(screen.getByLabelText(t.vendorPriceFactor), { target: { value: '2.5' } });
      fireEvent.click(screen.getByRole('button', { name: t.vendorPriceSave }));
      await waitFor(() =>
        expect(setVendorAccountPrice).toHaveBeenCalledWith('va_1', {
          monthly_price: 20,
          currency: 'EUR',
          manual_factor: 2.5,
        }),
      );
    });

    it('does not save an empty or non-positive price', async () => {
      const { setVendorAccountPrice } = setup(locale, makePrice());
      await screen.findByLabelText(t.vendorPriceMonthly);
      expect(screen.getByRole('button', { name: t.vendorPriceSave })).toBeDisabled();
      fireEvent.change(screen.getByLabelText(t.vendorPriceMonthly), { target: { value: '0' } });
      expect(screen.getByRole('button', { name: t.vendorPriceSave })).toBeDisabled();
      expect(setVendorAccountPrice).not.toHaveBeenCalled();
    });

    it('prefills the current price and factor', async () => {
      setup(
        locale,
        makePrice({
          current: {
            valid_from: '2026-11-01T00:00:00Z',
            monthly_price: 200,
            currency: 'USD',
            manual_factor: 4,
          },
        }),
      );
      expect(await screen.findByLabelText(t.vendorPriceMonthly)).toHaveValue(200);
      expect(screen.getByLabelText(t.vendorPriceFactor)).toHaveValue(4);
    });

    it('toggling the switch sends only auto_usage_refresh, not a price', async () => {
      const { setVendorAccountPrice } = setup(
        locale,
        makePrice({
          current: {
            valid_from: '2026-11-01T00:00:00Z',
            monthly_price: 200,
            currency: 'EUR',
            manual_factor: null,
          },
          auto_usage_refresh: false,
        }),
      );
      const toggle = await screen.findByRole('switch', { name: t.vendorPriceAuto });
      expect(toggle).not.toBeChecked();
      fireEvent.click(toggle);
      await waitFor(() =>
        expect(setVendorAccountPrice).toHaveBeenCalledWith('va_1', { auto_usage_refresh: true }),
      );
      await waitFor(() => expect(toggle).toBeChecked());
      expect(setVendorAccountPrice).toHaveBeenCalledTimes(1);
    });

    it('says that saving the first price turns the switch on, and lets it be set before a price exists', async () => {
      const { setVendorAccountPrice } = setup(locale, makePrice());
      const toggle = await screen.findByRole('switch', { name: t.vendorPriceAuto });
      expect(toggle).toBeEnabled();
      expect(screen.getByText(t.vendorPriceAutoFirstNote)).toBeTruthy();
      expect(screen.getByText(t.vendorPriceAutoHelp)).toBeTruthy();
      fireEvent.click(toggle);
      await waitFor(() =>
        expect(setVendorAccountPrice).toHaveBeenCalledWith('va_1', { auto_usage_refresh: true }),
      );
    });

    it('hides the switch for an account without an active pull', async () => {
      setup(locale, makePrice(), { activePull: false });
      await screen.findByLabelText(t.vendorPriceMonthly);
      expect(screen.queryByRole('switch', { name: t.vendorPriceAuto })).toBeNull();
    });

    it('shows the no-rate note only for $ without a conversion rate', async () => {
      setup(locale, makePrice({ usd_convertible: false }));
      await screen.findByLabelText(t.vendorPriceMonthly);
      expect(screen.queryByText(t.vendorPriceNoRateNote)).toBeNull();
      await chooseCurrency(t.vendorPriceCurrency, '$');
      expect(screen.getByText(t.vendorPriceNoRateNote)).toBeTruthy();
    });

    it('does not show the note when the rate exists', async () => {
      setup(locale, makePrice({ usd_convertible: true }));
      await screen.findByLabelText(t.vendorPriceMonthly);
      await chooseCurrency(t.vendorPriceCurrency, '$');
      expect(screen.queryByText(t.vendorPriceNoRateNote)).toBeNull();
    });

    it('words the factor help for window accounts and credit plans', async () => {
      setup(locale, makePrice());
      await screen.findByLabelText(t.vendorPriceMonthly);
      expect(screen.getByText(t.vendorPriceFactorHelp)).toBeTruthy();
      cleanup();
      setup(locale, makePrice(), { creditPlan: true });
      await screen.findByLabelText(t.vendorPriceMonthly);
      expect(screen.getByText(t.vendorPriceFactorHelpCredits)).toBeTruthy();
      expect(screen.queryByText(t.vendorPriceFactorHelp)).toBeNull();
    });
  });
}

describe('VendorAccountPricePanel copy', () => {
  it('uses the specified wording', () => {
    expect(messages.de.vendorPriceTitle).toBe('Abo-Preis');
    expect(messages.en.vendorPriceTitle).toBe('Subscription price');
    expect(messages.de.vendorPriceFactorHelp).toBe(
      'Wochen-% pro 1 $ API-Gegenwert, wird genutzt solange kein Faktor gelernt ist',
    );
    expect(messages.en.vendorPriceFactorHelpCredits).toBe(
      'Credits per $1 API-equivalent, used until a factor has been learned',
    );
    expect(messages.de.vendorPriceNoRateNote).toBe(
      'Ohne Umrechnungskurs werden die Kosten dieses Kontos in $ angezeigt.',
    );
  });
});

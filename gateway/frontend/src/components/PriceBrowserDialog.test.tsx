// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PriceBrowserDialog } from './PriceBrowserDialog';
import { messages, type Locale } from '../i18n';
import { PortalApiError, type PriceListModel } from '../api';

const t = messages.en;

const MODELS: PriceListModel[] = [
  {
    id: 'claude-a',
    list: {
      input_per_mtok: 3,
      output_per_mtok: 15,
      cache_read_per_mtok: 0.3,
      cache_write_per_mtok: 3.75,
      input_above_200k_per_mtok: 6,
      output_above_200k_per_mtok: 22.5,
    },
  },
  {
    id: 'custom-e',
    override: {
      input_per_mtok: 7,
      output_per_mtok: 8,
      cache_read_per_mtok: 0,
      cache_write_per_mtok: 0,
    },
  },
  {
    id: 'gemini-x',
    list: {
      input_per_mtok: 1,
      output_per_mtok: 2,
      cache_read_per_mtok: 0,
      cache_write_per_mtok: 0,
    },
  },
  {
    id: 'gemini/gemini-x',
    list: {
      input_per_mtok: 1,
      output_per_mtok: 2,
      cache_read_per_mtok: 0,
      cache_write_per_mtok: 0,
    },
  },
  {
    id: 'gpt-b',
    list: {
      input_per_mtok: 1.25,
      output_per_mtok: 10,
      cache_read_per_mtok: 0,
      cache_write_per_mtok: 0,
    },
  },
  {
    id: 'over-d',
    list: {
      input_per_mtok: 5,
      output_per_mtok: 10,
      cache_read_per_mtok: 0,
      cache_write_per_mtok: 0,
      input_above_200k_per_mtok: 11,
      output_above_200k_per_mtok: 20,
    },
    override: {
      input_per_mtok: 6,
      output_per_mtok: 12,
      cache_read_per_mtok: 0.6,
      cache_write_per_mtok: 0,
    },
  },
  {
    id: 'unpriced-c',
    list: {
      input_per_mtok: 0,
      output_per_mtok: 0,
      cache_read_per_mtok: 0,
      cache_write_per_mtok: 0,
    },
  },
];

// The overrides MODELS already carries.
const STORED_OVERRIDES = {
  'custom-e': { input: 7, output: 8 },
  'over-d': { input: 6, output: 12, cache_read: 0.6 },
};

function setup(models: PriceListModel[] = MODELS, onClose = vi.fn()) {
  const getPriceListModels = vi.fn(async () => models);
  const updateSystemSettings = vi.fn(async (_body: Record<string, unknown>) => ({}) as never);
  const onSaved = vi.fn();
  render(
    <PriceBrowserDialog
      open
      onClose={onClose}
      t={t}
      api={{ getPriceListModels, updateSystemSettings }}
      onSaved={onSaved}
    />,
  );
  return { getPriceListModels, updateSystemSettings, onSaved, onClose };
}

function row(id: string): HTMLElement {
  const tr = screen.getByText(id).closest('tr');
  if (!tr) throw new Error(`no row for ${id}`);
  return tr;
}

function sentOverrides(update: ReturnType<typeof setup>['updateSystemSettings']): unknown {
  const body = update.mock.calls[0][0] as { vendor_model_price_overrides: string };
  return JSON.parse(body.vendor_model_price_overrides);
}

function type(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

describe('PriceBrowserDialog', () => {
  afterEach(cleanup);

  it('lists the models sorted and the search narrows them case-insensitively', async () => {
    setup();
    await screen.findByText('claude-a');
    const ids = screen
      .getAllByRole('row')
      .slice(1)
      .map((r) => within(r).getAllByRole('cell')[0].firstChild?.textContent);
    expect(ids).toEqual([
      'claude-a',
      'custom-e',
      'gemini-x',
      'gemini/gemini-x',
      'gpt-b',
      'over-d',
      'unpriced-c',
    ]);

    fireEvent.change(screen.getByLabelText(t.settingsPriceBrowserSearch), {
      target: { value: 'GPT' },
    });
    expect(screen.getByText('gpt-b')).toBeInTheDocument();
    expect(screen.queryByText('claude-a')).not.toBeInTheDocument();
  });

  it('shows only overrides on demand', async () => {
    setup();
    await screen.findByText('claude-a');
    fireEvent.click(screen.getByLabelText(t.settingsPriceBrowserOverridesOnly));
    expect(screen.getByText('over-d')).toBeInTheDocument();
    expect(screen.getByText('custom-e')).toBeInTheDocument();
    expect(screen.queryByText('claude-a')).not.toBeInTheDocument();
  });

  it('shows the override with a chip and the list price, and marks unpriced and fallback cells', async () => {
    setup();
    await screen.findByText('claude-a');
    const over = within(row('over-d'));
    expect(over.getByText(t.settingsPriceBrowserOverrideChip)).toBeInTheDocument();
    expect(over.getAllByRole('cell')[1]).toHaveTextContent(/^6/);
    expect(over.getByText(t.settingsPriceBrowserList('5 / 10'))).toBeInTheDocument();
    expect(over.getByText('0.6')).toBeInTheDocument();

    const unpriced = within(row('unpriced-c'));
    expect(unpriced.getByText(t.settingsPriceBrowserNoPrice)).toBeInTheDocument();
    expect(unpriced.getAllByText('—').length).toBeGreaterThanOrEqual(4);

    // No cache price: the input price is shown, marked as the fallback.
    expect(
      within(row('gpt-b')).getAllByText(`(${t.settingsPriceBrowserCacheFallback})`),
    ).toHaveLength(2);
    expect(within(row('claude-a')).getByText('6 / 22.5')).toBeInTheDocument();
  });

  it('does not show the list long-context tier as in force on an overridden row', async () => {
    setup();
    await screen.findByText('claude-a');
    const cell = within(row('over-d')).getAllByRole('cell')[5];
    // The override replaces the whole price, so the tier is only a list figure.
    expect(cell).toHaveTextContent(/^—/);
    expect(cell).toHaveTextContent(t.settingsPriceBrowserList('11 / 20'));
    expect(cell).toHaveTextContent(t.settingsPriceBrowserNoLongTier);
    expect(within(row('over-d')).queryByText('11 / 20')).not.toBeInTheDocument();
  });

  it('prefills an unpriced row empty so a price has to be typed', async () => {
    setup();
    await screen.findByText('claude-a');
    fireEvent.click(
      screen.getByRole('button', { name: `${t.settingsPriceBrowserEdit} unpriced-c` }),
    );
    expect((screen.getByLabelText(t.settingsModelPricesInput) as HTMLInputElement).value).toBe('');
    expect((screen.getByLabelText(t.settingsModelPricesOutput) as HTMLInputElement).value).toBe('');
    expect(screen.getByRole('button', { name: t.settingsPriceBrowserApply })).toBeDisabled();
  });

  it('keeps Save disabled while the list failed to load', async () => {
    const getPriceListModels = vi.fn(async () => {
      throw new PortalApiError(500, 'price_list.failed', 'price list operation failed');
    });
    render(
      <PriceBrowserDialog
        open
        onClose={vi.fn()}
        t={t}
        api={{ getPriceListModels, updateSystemSettings: vi.fn() }}
        onSaved={vi.fn()}
      />,
    );
    expect(await screen.findByText(/price_list\.failed/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
    expect(screen.getByRole('button', { name: t.settingsPriceBrowserAddModel })).toBeDisabled();
  });

  it('counts typed but unapplied input as unsaved', async () => {
    const { onClose } = setup();
    await screen.findByText('claude-a');
    fireEvent.click(screen.getByRole('button', { name: `${t.settingsPriceBrowserEdit} gpt-b` }));
    type(t.settingsModelPricesInput, '9');
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));
    expect(await screen.findByText(t.settingsPriceBrowserDiscardTitle)).toBeInTheDocument();
    expect(onClose).not.toHaveBeenCalled();
  });

  it('confirms a save and offers Close instead of Cancel once nothing is staged', async () => {
    setup();
    await screen.findByText('claude-a');
    expect(screen.getByRole('button', { name: t.settingsPriceBrowserClose })).toBeInTheDocument();
    fireEvent.click(
      screen.getByRole('button', { name: `${t.settingsPriceBrowserRemoveOverride} over-d` }),
    );
    expect(screen.queryByRole('button', { name: t.settingsPriceBrowserClose })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(await screen.findByText(t.settingsPriceBrowserSaved)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.settingsPriceBrowserClose })).toBeInTheDocument();
  });

  it('writes the previous overrides plus only the edited row', async () => {
    const { updateSystemSettings, getPriceListModels, onSaved } = setup();
    await screen.findByText('claude-a');
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();

    fireEvent.click(screen.getByRole('button', { name: `${t.settingsPriceBrowserEdit} gpt-b` }));
    // Prefilled from the list; an empty cache price stays empty.
    expect((screen.getByLabelText(t.settingsModelPricesInput) as HTMLInputElement).value).toBe(
      '1.25',
    );
    type(t.settingsModelPricesInput, '2');
    type(t.settingsModelPricesCacheRead, '0.2');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserApply }));
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(updateSystemSettings).toHaveBeenCalledTimes(1));
    // Untouched list rows (also the unpriced 0/0 one) are never stored.
    expect(sentOverrides(updateSystemSettings)).toEqual({
      ...STORED_OVERRIDES,
      'gpt-b': { input: 2, output: 10, cache_read: 0.2 },
    });
    await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1));
    expect(getPriceListModels).toHaveBeenCalledTimes(2);
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
  });

  it('removes only the chosen override', async () => {
    const { updateSystemSettings } = setup();
    await screen.findByText('claude-a');
    fireEvent.click(
      screen.getByRole('button', { name: `${t.settingsPriceBrowserRemoveOverride} over-d` }),
    );
    expect(
      within(row('over-d')).queryByText(t.settingsPriceBrowserOverrideChip),
    ).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
    expect(sentOverrides(updateSystemSettings)).toEqual({ 'custom-e': { input: 7, output: 8 } });
  });

  it('adds a model that is not in the list', async () => {
    const { updateSystemSettings } = setup();
    await screen.findByText('claude-a');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserAddModel }));
    type(t.settingsModelPricesModel, 'brand-new');
    type(t.settingsModelPricesInput, '1');
    type(t.settingsModelPricesOutput, '4');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserApply }));
    expect(screen.getByText('brand-new')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
    expect(sentOverrides(updateSystemSettings)).toEqual({
      ...STORED_OVERRIDES,
      'brand-new': { input: 1, output: 4 },
    });
  });

  it('disables Apply on invalid input', async () => {
    setup();
    await screen.findByText('claude-a');
    fireEvent.click(screen.getByRole('button', { name: `${t.settingsPriceBrowserEdit} gpt-b` }));
    const apply = screen.getByRole('button', { name: t.settingsPriceBrowserApply });
    expect(apply).not.toBeDisabled();
    type(t.settingsModelPricesOutput, '-1');
    expect(apply).toBeDisabled();
    expect(screen.getByText(t.settingsPriceBrowserInvalid)).toBeInTheDocument();
    type(t.settingsModelPricesOutput, '');
    expect(apply).toBeDisabled();
  });

  it('refuses a new model whose name is already an override', async () => {
    setup();
    await screen.findByText('claude-a');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserAddModel }));
    type(t.settingsModelPricesModel, 'over-d');
    type(t.settingsModelPricesInput, '1');
    type(t.settingsModelPricesOutput, '2');
    expect(screen.getByRole('button', { name: t.settingsPriceBrowserApply })).toBeDisabled();
  });

  it('asks before discarding staged changes, and Cancel in the confirm keeps the dialog', async () => {
    const { onClose } = setup();
    await screen.findByText('claude-a');
    fireEvent.click(
      screen.getByRole('button', { name: `${t.settingsPriceBrowserRemoveOverride} over-d` }),
    );
    fireEvent.click(screen.getAllByRole('button', { name: t.cancel })[0]);
    const confirm = await screen.findByText(t.settingsPriceBrowserDiscardTitle);
    const confirmDialog = confirm.closest('[role="dialog"]') as HTMLElement;
    fireEvent.click(within(confirmDialog).getByRole('button', { name: t.cancel }));
    await waitFor(() =>
      expect(screen.queryByText(t.settingsPriceBrowserDiscardTitle)).not.toBeInTheDocument(),
    );
    expect(onClose).not.toHaveBeenCalled();
    expect(screen.getByText(t.settingsPriceBrowserTitle)).toBeInTheDocument();

    fireEvent.click(screen.getAllByRole('button', { name: t.cancel })[0]);
    const again = (await screen.findByText(t.settingsPriceBrowserDiscardTitle)).closest(
      '[role="dialog"]',
    ) as HTMLElement;
    fireEvent.click(within(again).getByRole('button', { name: t.settingsPriceBrowserDiscard }));
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it('closes at once without staged changes', async () => {
    const { onClose } = setup();
    await screen.findByText('claude-a');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserClose }));
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(screen.queryByText(t.settingsPriceBrowserDiscardTitle)).not.toBeInTheDocument();
  });

  it('shows the localised error when the backend rejects the overrides', async () => {
    const { updateSystemSettings, onSaved } = setup();
    updateSystemSettings.mockRejectedValueOnce(
      new PortalApiError(400, 'system.price_overrides_invalid', 'bad'),
    );
    await screen.findByText('claude-a');
    fireEvent.click(
      screen.getByRole('button', { name: `${t.settingsPriceBrowserRemoveOverride} over-d` }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(
      await screen.findByText(
        `system.price_overrides_invalid: ${t.errorSystemPriceOverridesInvalid}`,
      ),
    ).toBeInTheDocument();
    expect(onSaved).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: t.save })).not.toBeDisabled();
  });

  it('pages the list at 50 rows', async () => {
    const many: PriceListModel[] = Array.from({ length: 120 }, (_, i) => ({
      id: `m-${String(i).padStart(3, '0')}`,
      list: {
        input_per_mtok: 1,
        output_per_mtok: 1,
        cache_read_per_mtok: 0,
        cache_write_per_mtok: 0,
      },
    }));
    setup(many);
    await screen.findByText('m-000');
    expect(screen.getAllByRole('row')).toHaveLength(51);
    fireEvent.click(screen.getByRole('button', { name: /next page/i }));
    expect(screen.getByText('m-050')).toBeInTheDocument();
    expect(screen.queryByText('m-000')).not.toBeInTheDocument();
  });
});

for (const locale of ['de', 'en'] as readonly Locale[]) {
  describe(`PriceBrowserDialog bare-name hint [${locale}]`, () => {
    afterEach(cleanup);

    it('hints on a prefixed row whose bare name is itself a list row', async () => {
      const lt = messages[locale];
      const getPriceListModels = vi.fn(async () => MODELS);
      render(
        <PriceBrowserDialog
          open
          onClose={vi.fn()}
          t={lt}
          api={{ getPriceListModels, updateSystemSettings: vi.fn() }}
          onSaved={vi.fn()}
        />,
      );
      await screen.findByText('claude-a');
      const hint = lt.settingsPriceBrowserBareHint('gemini-x');
      expect(hint).toBe(
        locale === 'de'
          ? 'Anfragen ohne Präfix nutzen die Zeile ‚gemini-x‘'
          : "Requests without the prefix use the row 'gemini-x'",
      );
      expect(within(row('gemini/gemini-x')).getByText(hint)).toBeInTheDocument();
      // The bare row and rows without a bare twin carry no hint.
      expect(within(row('gemini-x')).queryByText(hint)).not.toBeInTheDocument();
      expect(screen.getAllByText(hint)).toHaveLength(1);
    });

    it('has the modal strings', () => {
      const lt = messages[locale];
      expect(lt.settingsPriceBrowserOpen).toBe(
        locale === 'de' ? 'Modelle & Preise' : 'Models & prices',
      );
      expect(lt.settingsPriceBrowserOverrideCount(2)).toBe(
        locale === 'de' ? '2 Overrides aktiv' : '2 overrides active',
      );
      expect(lt.settingsPriceBrowserApply).toBe(locale === 'de' ? 'Übernehmen' : 'Apply');
    });
  });
}

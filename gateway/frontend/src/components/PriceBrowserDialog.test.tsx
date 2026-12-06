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

// The accessible name of a row editor input: the field label plus the model.
function fieldFor(label: string, model: string): string {
  return t.settingsPriceBrowserFieldFor(label, model);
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
    expect(
      (
        screen.getByLabelText(
          fieldFor(t.settingsModelPricesInput, 'unpriced-c'),
        ) as HTMLInputElement
      ).value,
    ).toBe('');
    expect(
      (
        screen.getByLabelText(
          fieldFor(t.settingsModelPricesOutput, 'unpriced-c'),
        ) as HTMLInputElement
      ).value,
    ).toBe('');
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
    type(fieldFor(t.settingsModelPricesInput, 'gpt-b'), '9');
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
    expect(
      (screen.getByLabelText(fieldFor(t.settingsModelPricesInput, 'gpt-b')) as HTMLInputElement)
        .value,
    ).toBe('1.25');
    type(fieldFor(t.settingsModelPricesInput, 'gpt-b'), '2');
    type(fieldFor(t.settingsModelPricesCacheRead, 'gpt-b'), '0.2');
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
    type(fieldFor(t.settingsModelPricesOutput, 'gpt-b'), '-1');
    expect(apply).toBeDisabled();
    expect(screen.getByText(t.settingsPriceBrowserInvalid)).toBeInTheDocument();
    type(fieldFor(t.settingsModelPricesOutput, 'gpt-b'), '');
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

const PRICED = {
  input_per_mtok: 1,
  output_per_mtok: 2,
  cache_read_per_mtok: 0,
  cache_write_per_mtok: 0,
};
const UNPRICED = { ...PRICED, input_per_mtok: 0, output_per_mtok: 0 };

describe('PriceBrowserDialog guards and feedback', () => {
  afterEach(cleanup);

  it('hints on an undated row whose priced dated versions keep their own price', async () => {
    const models: PriceListModel[] = [
      { id: 'gpt-4o', list: PRICED },
      { id: 'gpt-4o-2024-08-06', list: PRICED },
      { id: 'gpt-4o-2024-11-20', list: PRICED },
      { id: 'm', list: PRICED },
      { id: 'm-20250101', list: PRICED },
      { id: 'm-20250202', list: PRICED },
      { id: 'm-20250303', list: PRICED },
      { id: 'm-20250404', list: PRICED },
      { id: 'solo', list: PRICED },
      // The only dated version is unpriced, so Lookup skips it: no hint.
      { id: 'u', list: PRICED },
      { id: 'u-2025-01-01', list: UNPRICED },
    ];
    setup(models);
    await screen.findByText('gpt-4o');
    expect(
      within(row('gpt-4o')).getByText(
        t.settingsPriceBrowserDatedHint('gpt-4o-2024-08-06, gpt-4o-2024-11-20'),
      ),
    ).toBeInTheDocument();
    // A long list is cut after three ids and counts the rest.
    expect(
      within(row('m')).getByText(
        t.settingsPriceBrowserDatedHint('m-20250101, m-20250202, m-20250303 +1'),
      ),
    ).toBeInTheDocument();
    expect(within(row('solo')).queryByText(/Does not apply/)).not.toBeInTheDocument();
    expect(within(row('u')).queryByText(/Does not apply/)).not.toBeInTheDocument();
    // Dated rows themselves carry no hint.
    expect(within(row('gpt-4o-2024-08-06')).queryByText(/Does not apply/)).not.toBeInTheDocument();
  });

  it('gives no bare-name hint when the bare row is unpriced', async () => {
    const models: PriceListModel[] = [
      { id: 'foo', list: UNPRICED },
      { id: 'gemini/foo', list: PRICED },
      { id: 'bar', list: PRICED },
      { id: 'gemini/bar', list: PRICED },
    ];
    setup(models);
    await screen.findByText('gemini/foo');
    expect(within(row('gemini/foo')).queryByText(/Requests without the prefix/)).toBeNull();
    expect(
      within(row('gemini/bar')).getByText(t.settingsPriceBrowserBareHint('bar')),
    ).toBeInTheDocument();
  });

  it('never hides the open editor behind search, the filter or the pager', async () => {
    const many: PriceListModel[] = Array.from({ length: 120 }, (_, i) => ({
      id: `m-${String(i).padStart(3, '0')}`,
      list: PRICED,
    }));
    setup(many);
    await screen.findByText('m-000');
    fireEvent.click(screen.getByRole('button', { name: `${t.settingsPriceBrowserEdit} m-000` }));
    expect(screen.getByLabelText(t.settingsPriceBrowserSearch)).toBeDisabled();
    expect(screen.getByLabelText(t.settingsPriceBrowserOverridesOnly)).toBeDisabled();
    expect(screen.getByRole('button', { name: /next page/i })).toBeDisabled();
    expect(
      screen.getByLabelText(fieldFor(t.settingsModelPricesInput, 'm-000')),
    ).toBeInTheDocument();
    // Discarding the input hands the controls back.
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserEditCancel }));
    expect(screen.getByLabelText(t.settingsPriceBrowserSearch)).toBeEnabled();
    expect(screen.getByLabelText(t.settingsPriceBrowserOverridesOnly)).toBeEnabled();
    expect(screen.getByRole('button', { name: /next page/i })).toBeEnabled();
  });

  it('keeps stored model names verbatim on save', async () => {
    const models: PriceListModel[] = [
      { id: ' spaced', override: { ...PRICED, input_per_mtok: 3 } },
      { id: 'gpt-b', list: PRICED },
    ];
    const { updateSystemSettings } = setup(models);
    await screen.findByText('gpt-b');
    fireEvent.click(screen.getByRole('button', { name: `${t.settingsPriceBrowserEdit} gpt-b` }));
    type(fieldFor(t.settingsModelPricesInput, 'gpt-b'), '5');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserApply }));
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
    expect(sentOverrides(updateSystemSettings)).toEqual({
      ' spaced': { input: 3, output: 2 },
      'gpt-b': { input: 5, output: 2 },
    });
  });

  it('trims only the name typed for a new model', async () => {
    const { updateSystemSettings } = setup();
    await screen.findByText('claude-a');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserAddModel }));
    type(t.settingsModelPricesModel, '  fresh  ');
    type(t.settingsModelPricesInput, '1');
    type(t.settingsModelPricesOutput, '2');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserApply }));
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
    expect(sentOverrides(updateSystemSettings)).toMatchObject({ fresh: { input: 1, output: 2 } });
  });

  it('offers to clear stored overrides that cannot be read', async () => {
    const getPriceListModels = vi
      .fn<() => Promise<PriceListModel[]>>()
      .mockRejectedValueOnce(
        new PortalApiError(409, 'price_list.overrides_unreadable', 'cannot be read'),
      )
      .mockResolvedValue(MODELS.filter((m) => !m.override));
    const updateSystemSettings = vi.fn(async (_body: Record<string, unknown>) => ({}) as never);
    const onSaved = vi.fn();
    render(
      <PriceBrowserDialog
        open
        onClose={vi.fn()}
        t={t}
        api={{ getPriceListModels, updateSystemSettings }}
        onSaved={onSaved}
      />,
    );
    expect(
      await screen.findByText(
        `price_list.overrides_unreadable: ${t.errorPriceListOverridesUnreadable}`,
      ),
    ).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();

    // Declining the confirmation sends nothing.
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserClearOverrides }));
    const confirm = (await screen.findByText(t.settingsPriceBrowserClearOverridesTitle)).closest(
      '[role="dialog"]',
    ) as HTMLElement;
    expect(within(confirm).getByText(/cannot be undone/)).toBeInTheDocument();
    expect(within(confirm).getByText(/system settings/)).toBeInTheDocument();
    fireEvent.click(within(confirm).getByRole('button', { name: t.cancel }));
    await waitFor(() =>
      expect(screen.queryByText(t.settingsPriceBrowserClearOverridesTitle)).toBeNull(),
    );
    expect(updateSystemSettings).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserClearOverrides }));
    const again = (await screen.findByText(t.settingsPriceBrowserClearOverridesTitle)).closest(
      '[role="dialog"]',
    ) as HTMLElement;
    fireEvent.click(
      within(again).getByRole('button', { name: t.settingsPriceBrowserClearOverrides }),
    );
    await waitFor(() =>
      expect(updateSystemSettings).toHaveBeenCalledWith({ vendor_model_price_overrides: '' }),
    );
    expect(await screen.findByText('claude-a')).toBeInTheDocument();
    expect(screen.queryByText(/price_list\.overrides_unreadable/)).toBeNull();
    expect(onSaved).toHaveBeenCalledTimes(1);
    expect(getPriceListModels).toHaveBeenCalledTimes(2);
    expect(screen.getByText(t.settingsPriceBrowserCleared)).toBeInTheDocument();
  });

  it('does not offer clearing for other load failures', async () => {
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
    expect(
      await screen.findByText(`price_list.failed: ${t.errorPriceListFailed}`),
    ).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.settingsPriceBrowserClearOverrides })).toBeNull();
  });

  it('moves focus into the editor and back to the row afterwards', async () => {
    setup();
    await screen.findByText('claude-a');
    const editGptB = () =>
      screen.getByRole('button', { name: `${t.settingsPriceBrowserEdit} gpt-b` });

    fireEvent.click(editGptB());
    expect(screen.getByLabelText(fieldFor(t.settingsModelPricesInput, 'gpt-b'))).toHaveFocus();
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserEditCancel }));
    await waitFor(() => expect(editGptB()).toHaveFocus());

    fireEvent.click(editGptB());
    type(fieldFor(t.settingsModelPricesInput, 'gpt-b'), '2');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserApply }));
    await waitFor(() => expect(editGptB()).toHaveFocus());
  });

  it('moves focus into the model field of a new row and back to Add model on discard', async () => {
    setup();
    await screen.findByText('claude-a');
    const add = screen.getByRole('button', { name: t.settingsPriceBrowserAddModel });
    fireEvent.click(add);
    expect(screen.getByLabelText(t.settingsModelPricesModel)).toHaveFocus();
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserEditCancel }));
    await waitFor(() =>
      expect(screen.getByRole('button', { name: t.settingsPriceBrowserAddModel })).toHaveFocus(),
    );
  });

  it('names the actions column', async () => {
    setup();
    await screen.findByText('claude-a');
    expect(
      screen.getByRole('columnheader', { name: t.settingsPriceBrowserActions }),
    ).toBeInTheDocument();
  });

  it('summarises the staged changes beside Save', async () => {
    setup();
    await screen.findByText('claude-a');
    expect(screen.queryByText(/changed|removed|added/)).toBeNull();

    fireEvent.click(
      screen.getByRole('button', { name: `${t.settingsPriceBrowserRemoveOverride} custom-e` }),
    );
    expect(screen.getByText('1 removed')).toBeInTheDocument();

    // over-d has a stored override: a new price is a change.
    fireEvent.click(screen.getByRole('button', { name: `${t.settingsPriceBrowserEdit} over-d` }));
    type(fieldFor(t.settingsModelPricesInput, 'over-d'), '9');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserApply }));
    // gpt-b is only listed: a price on it is a new override, so "added".
    fireEvent.click(screen.getByRole('button', { name: `${t.settingsPriceBrowserEdit} gpt-b` }));
    type(fieldFor(t.settingsModelPricesInput, 'gpt-b'), '2');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserApply }));
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserAddModel }));
    type(t.settingsModelPricesModel, 'brand-new');
    type(t.settingsModelPricesInput, '1');
    type(t.settingsModelPricesOutput, '4');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserApply }));
    expect(screen.getByText('1 changed, 1 removed, 2 added')).toBeInTheDocument();

    // Removing a model that was only staged leaves nothing to save for it.
    fireEvent.click(
      screen.getByRole('button', { name: `${t.settingsPriceBrowserRemoveOverride} brand-new` }),
    );
    expect(screen.getByText('1 changed, 1 removed, 1 added')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await screen.findByText(t.settingsPriceBrowserSaved);
    expect(screen.queryByText(/changed|removed|added/)).toBeNull();
  });

  it('treats staging and removing an override that is not stored as a no-op', async () => {
    const { onClose } = setup();
    await screen.findByText('claude-a');
    fireEvent.click(screen.getByRole('button', { name: `${t.settingsPriceBrowserEdit} gpt-b` }));
    type(fieldFor(t.settingsModelPricesInput, 'gpt-b'), '2');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserApply }));
    expect(screen.getByText('1 added')).toBeInTheDocument();

    fireEvent.click(
      screen.getByRole('button', { name: `${t.settingsPriceBrowserRemoveOverride} gpt-b` }),
    );
    expect(screen.queryByText(/changed|removed|added/)).toBeNull();
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
    // Nothing is staged, so closing asks nothing.
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserClose }));
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(screen.queryByText(t.settingsPriceBrowserDiscardTitle)).toBeNull();
  });

  it('moves focus to Add model after Apply on a row that is not shown', async () => {
    const many: PriceListModel[] = Array.from({ length: 120 }, (_, i) => ({
      id: `m-${String(i).padStart(3, '0')}`,
      list: PRICED,
    }));
    setup(many);
    await screen.findByText('m-000');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserAddModel }));
    type(t.settingsModelPricesModel, 'zzz-last');
    type(t.settingsModelPricesInput, '1');
    type(t.settingsModelPricesOutput, '2');
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserApply }));
    // zzz-last sorts onto the last page, so it has no Edit button here.
    expect(screen.queryByText('zzz-last')).toBeNull();
    await waitFor(() =>
      expect(screen.getByRole('button', { name: t.settingsPriceBrowserAddModel })).toHaveFocus(),
    );
  });

  it('asks before closing with staged changes on Escape', async () => {
    const { onClose } = setup();
    await screen.findByText('claude-a');
    fireEvent.click(
      screen.getByRole('button', { name: `${t.settingsPriceBrowserRemoveOverride} over-d` }),
    );
    fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' });
    expect(await screen.findByText(t.settingsPriceBrowserDiscardTitle)).toBeInTheDocument();
    expect(onClose).not.toHaveBeenCalled();
  });

  it('asks before closing with staged changes on a backdrop click', async () => {
    const { onClose } = setup();
    await screen.findByText('claude-a');
    fireEvent.click(
      screen.getByRole('button', { name: `${t.settingsPriceBrowserRemoveOverride} over-d` }),
    );
    const container = document.querySelector('.MuiDialog-container') as HTMLElement;
    fireEvent.mouseDown(container);
    fireEvent.click(container);
    expect(await screen.findByText(t.settingsPriceBrowserDiscardTitle)).toBeInTheDocument();
    expect(onClose).not.toHaveBeenCalled();
  });
});

for (const locale of ['de', 'en'] as readonly Locale[]) {
  describe(`PriceBrowserDialog wording [${locale}]`, () => {
    const lt = messages[locale];

    it('says override or overrides by count', () => {
      expect(lt.settingsPriceBrowserOverrideCount(1)).toBe(
        locale === 'de' ? '1 Override aktiv' : '1 override active',
      );
      expect(lt.settingsPriceBrowserOverrideCount(0)).toBe(
        locale === 'de' ? '0 Overrides aktiv' : '0 overrides active',
      );
    });

    it('words the dated-version hint and the staged summary', () => {
      expect(lt.settingsPriceBrowserDatedHint('a, b')).toBe(
        locale === 'de'
          ? 'Gilt nicht für Anfragen auf gelistete Versionen (a, b); dafür die jeweilige Zeile überschreiben'
          : 'Does not apply to requests for the listed versions (a, b); override those rows instead',
      );
      expect(lt.settingsPriceBrowserStagedSummary(2, 1, 1)).toBe(
        locale === 'de' ? '2 geändert, 1 entfernt, 1 hinzugefügt' : '2 changed, 1 removed, 1 added',
      );
      expect(lt.settingsPriceBrowserCleared).toBe(
        locale === 'de' ? 'Gespeicherte Overrides gelöscht' : 'Stored overrides cleared',
      );
      expect(lt.settingsPriceBrowserClearOverridesBody).toMatch(
        locale === 'de'
          ? /nicht rückgängig.*Systemeinstellungen/
          : /cannot be undone.*system settings/,
      );
      expect(lt.settingsPriceBrowserClearOverrides).toBe(
        locale === 'de' ? 'Gespeicherte Overrides löschen' : 'Clear stored overrides',
      );
    });
  });
}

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

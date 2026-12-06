// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PriceListPanel } from './PriceListPanel';
import { messages } from '../i18n';
import type { PriceListStatus } from '../api';

const t = messages.en;

const status: PriceListStatus = {
  source: 'builtin',
  source_ref: 'abc1234',
  loaded_at: '2026-12-01T00:00:00Z',
  model_count: 812,
  source_url: '',
};

function setup(overrides: string) {
  const api = {
    getPriceList: vi.fn(async () => status),
    loadPriceList: vi.fn(async () => status),
    uploadPriceList: vi.fn(async () => status),
    resetPriceList: vi.fn(async () => status),
    updateSystemSettings: vi.fn(async () => ({}) as never),
    getPriceListModels: vi.fn(async () => []),
  };
  render(<PriceListPanel t={t} api={api} overrides={overrides} onOverridesSaved={vi.fn()} />);
  return api;
}

describe('PriceListPanel', () => {
  afterEach(cleanup);

  it('shows the number of active overrides', async () => {
    setup('{"a":{"input":1,"output":2},"b":{"input":1,"output":2}}');
    expect(await screen.findByText(t.settingsPriceBrowserOverrideCount(2))).toBeInTheDocument();
  });

  it('hides the override line without overrides', async () => {
    setup('');
    await screen.findByText(/abc1234/);
    expect(screen.queryByText(/overrides active/)).not.toBeInTheDocument();
  });

  it('keeps the price browser closed while a load, upload or reset runs', async () => {
    const api = setup('');
    api.loadPriceList.mockReturnValue(new Promise<PriceListStatus>(() => {}));
    await screen.findByText(/abc1234/);
    const open = screen.getByRole('button', { name: t.settingsPriceBrowserOpen });
    expect(open).toBeEnabled();
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceListLoad }));
    await waitFor(() => expect(open).toBeDisabled());
  });

  it('opens the price browser from its button', async () => {
    const api = setup('');
    await screen.findByText(/abc1234/);
    fireEvent.click(screen.getByRole('button', { name: t.settingsPriceBrowserOpen }));
    expect(await screen.findByText(t.settingsPriceBrowserTitle)).toBeInTheDocument();
    expect(api.getPriceListModels).toHaveBeenCalledTimes(1);
  });
});

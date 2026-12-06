// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { CompareModelSelect } from './CompareModelSelect';
import { messages, type Locale } from '../i18n';
import type { CompareModel } from '../api';

afterEach(cleanup);

function model(id: string): CompareModel {
  return {
    id,
    has_cache_read: true,
    has_cache_write: true,
    input_per_mtok: 1,
    output_per_mtok: 2,
    cache_read_per_mtok: 0.1,
    cache_write_per_mtok: 1.25,
  };
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];
  const models = [model('claude-sonnet-4'), model('gemini/gemini-2.5-pro'), model('gpt-4o')];

  describe(`CompareModelSelect [${locale}]`, () => {
    it('lists Off first, then every model', () => {
      render(<CompareModelSelect t={t} value="" onChange={vi.fn()} models={models} />);
      fireEvent.mouseDown(screen.getByRole('combobox', { name: t.compareModelLabel }));
      const names = screen.getAllByRole('option').map((o) => o.textContent);
      expect(names).toEqual([
        t.compareModelOff,
        'claude-sonnet-4',
        'gemini/gemini-2.5-pro',
        'gpt-4o',
      ]);
    });

    it('shows the chosen model and emits a picked id', () => {
      const onChange = vi.fn();
      render(<CompareModelSelect t={t} value="gpt-4o" onChange={onChange} models={models} />);
      const box = screen.getByRole<HTMLInputElement>('combobox', { name: t.compareModelLabel });
      expect(box.value).toBe('gpt-4o');
      fireEvent.mouseDown(box);
      fireEvent.click(screen.getByRole('option', { name: 'claude-sonnet-4' }));
      expect(onChange).toHaveBeenCalledWith('claude-sonnet-4');
    });

    it('emits an empty id for Off', () => {
      const onChange = vi.fn();
      render(<CompareModelSelect t={t} value="gpt-4o" onChange={onChange} models={models} />);
      fireEvent.mouseDown(screen.getByRole('combobox', { name: t.compareModelLabel }));
      fireEvent.click(screen.getByRole('option', { name: t.compareModelOff }));
      expect(onChange).toHaveBeenCalledWith('');
    });

    it('shows an active model the list does not hold, with Off still offered', () => {
      const onChange = vi.fn();
      // The model list failed to load: no models, but a model is active.
      render(<CompareModelSelect t={t} value="gpt-4o" onChange={onChange} models={[]} />);
      const box = screen.getByRole<HTMLInputElement>('combobox', { name: t.compareModelLabel });
      expect(box.value).toBe('gpt-4o');
      fireEvent.mouseDown(box);
      const names = screen.getAllByRole('option').map((o) => o.textContent);
      expect(names).toEqual([t.compareModelOff, 'gpt-4o']);
      fireEvent.click(screen.getByRole('option', { name: t.compareModelOff }));
      expect(onChange).toHaveBeenCalledWith('');
    });
  });
}

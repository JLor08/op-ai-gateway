// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import {
  ModelPriceTable,
  parsePriceRows,
  priceRowsValid,
  serializePriceRows,
  type ModelPriceRow,
} from './ModelPriceTable';
import { messages } from '../i18n';

const t = messages.en;

function Editor({ initial }: { initial: ModelPriceRow[] }) {
  const [rows, setRows] = useState(initial);
  return <ModelPriceTable t={t} rows={rows} onChange={setRows} valid />;
}

function modelInputs(): HTMLInputElement[] {
  return screen.getAllByLabelText(t.settingsModelPricesModel) as HTMLInputElement[];
}

describe('ModelPriceTable', () => {
  afterEach(cleanup);

  it('keeps a row mounted while its model name is typed', () => {
    render(<Editor initial={parsePriceRows('{"a":{"input":1,"output":2}}')} />);
    const before = modelInputs()[0];
    fireEvent.change(before, { target: { value: 'ab' } });
    const after = modelInputs()[0];
    expect(after.value).toBe('ab');
    expect(after).toBe(before);
  });

  it('keeps the other rows mounted when one is removed', () => {
    render(
      <Editor
        initial={parsePriceRows('{"a":{"input":1,"output":2},"b":{"input":3,"output":4}}')}
      />,
    );
    const second = modelInputs()[1];
    fireEvent.click(screen.getAllByRole('button', { name: t.settingsModelPricesRemove })[0]);
    expect(modelInputs()).toHaveLength(1);
    expect(modelInputs()[0]).toBe(second);
    expect(second.value).toBe('b');
  });

  it('keeps an added row mounted when the row before it is removed', () => {
    render(<Editor initial={parsePriceRows('{"a":{"input":1,"output":2}}')} />);
    fireEvent.click(screen.getByRole('button', { name: t.settingsModelPricesAdd }));
    const added = modelInputs()[1];
    fireEvent.change(added, { target: { value: 'new' } });
    fireEvent.click(screen.getAllByRole('button', { name: t.settingsModelPricesRemove })[0]);
    expect(modelInputs()).toEqual([added]);
    expect(added.value).toBe('new');
  });

  it('ignores the row id in validation and serialisation', () => {
    const rows = parsePriceRows('{"m":{"input":1,"output":2,"cache_read":0.5}}');
    expect(priceRowsValid(rows)).toBe(true);
    expect(JSON.parse(serializePriceRows(rows))).toEqual({
      m: { input: 1, output: 2, cache_read: 0.5 },
    });
    expect(
      priceRowsValid([
        ...rows,
        { ...rows[0], id: 'other', model: '', input: '', output: '', cacheRead: '' },
      ]),
    ).toBe(true);
  });
});

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { parsePriceRows, priceRowsValid, serializePriceRows } from './priceRows';

describe('price rows', () => {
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

  it('rejects duplicate names and missing or negative prices', () => {
    const [a] = parsePriceRows('{"m":{"input":1,"output":2}}');
    expect(priceRowsValid([a, { ...a, id: 'dup' }])).toBe(false);
    expect(priceRowsValid([{ ...a, output: '' }])).toBe(false);
    expect(priceRowsValid([{ ...a, cacheRead: '-1' }])).toBe(false);
  });

  it('omits empty cache prices and yields "" for no rows', () => {
    expect(serializePriceRows(parsePriceRows('{"m":{"input":1,"output":2}}'))).toBe(
      '{"m":{"input":1,"output":2}}',
    );
    expect(serializePriceRows([])).toBe('');
    expect(parsePriceRows('not json')).toEqual([]);
  });

  it('keeps stored model names verbatim, spaces included', () => {
    const rows = parsePriceRows('{" gpt-x":{"input":1,"output":2},"gpt-x":{"input":3,"output":4}}');
    expect(priceRowsValid(rows)).toBe(true);
    expect(JSON.parse(serializePriceRows(rows))).toEqual({
      ' gpt-x': { input: 1, output: 2 },
      'gpt-x': { input: 3, output: 4 },
    });
  });
});

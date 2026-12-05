// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Button, FormHelperText, Stack } from '@mui/material';
import type { Translation } from './shared/types';
import { Field } from './shared/Field';

// One editable row of the admin model price list; all prices are USD per 1M
// tokens, kept as strings while the admin types. id keys the row in the editor
// (stable while its model name is typed or another row is removed) and is
// never sent.
export type ModelPriceRow = {
  id: string;
  model: string;
  input: string;
  output: string;
  cacheRead: string;
  cacheWrite: string;
};

// The admin-entered fields of a row (everything but its id).
const ENTRY_FIELDS = ['model', 'input', 'output', 'cacheRead', 'cacheWrite'] as const;

let addedRows = 0;

// A blank row with an id no stored or earlier added row has.
function emptyRow(): ModelPriceRow {
  addedRows += 1;
  return {
    id: `added-${addedRows}`,
    model: '',
    input: '',
    output: '',
    cacheRead: '',
    cacheWrite: '',
  };
}

// Rows for the stored JSON ({"<model>": {input, output, cache_read, cache_write}}).
// An empty or unreadable value yields no rows (the backend never stores one).
export function parsePriceRows(raw: string): ModelPriceRow[] {
  if (raw.trim() === '') return [];
  try {
    const parsed = JSON.parse(raw) as Record<
      string,
      { input?: number; output?: number; cache_read?: number; cache_write?: number }
    >;
    // Stored rows are keyed by position, so parsing the same value again
    // yields the same ids.
    return Object.entries(parsed).map(([model, p], index) => ({
      id: `stored-${index}`,
      model,
      input: String(p.input ?? ''),
      output: String(p.output ?? ''),
      cacheRead: p.cache_read ? String(p.cache_read) : '',
      cacheWrite: p.cache_write ? String(p.cache_write) : '',
    }));
  } catch {
    return [];
  }
}

function blank(row: ModelPriceRow): boolean {
  return ENTRY_FIELDS.every((field) => row[field].trim() === '');
}

function validPrice(v: string, required: boolean): boolean {
  if (v.trim() === '') return !required;
  const n = Number(v);
  return Number.isFinite(n) && n >= 0;
}

// Fully blank rows are ignored; every other row needs a unique model name, an
// input and an output price; cache prices are optional.
export function priceRowsValid(rows: ModelPriceRow[]): boolean {
  const seen = new Set<string>();
  for (const row of rows) {
    if (blank(row)) continue;
    const model = row.model.trim();
    if (model === '' || seen.has(model)) return false;
    seen.add(model);
    if (
      !validPrice(row.input, true) ||
      !validPrice(row.output, true) ||
      !validPrice(row.cacheRead, false) ||
      !validPrice(row.cacheWrite, false)
    ) {
      return false;
    }
  }
  return true;
}

// The JSON the backend stores; "" when there are no rows. Empty cache prices
// are not sent. Call only on valid rows.
export function serializePriceRows(rows: ModelPriceRow[]): string {
  const out: Record<string, Record<string, number>> = {};
  for (const row of rows) {
    if (blank(row)) continue;
    const entry: Record<string, number> = {
      input: Number(row.input),
      output: Number(row.output),
    };
    if (row.cacheRead.trim() !== '') entry.cache_read = Number(row.cacheRead);
    if (row.cacheWrite.trim() !== '') entry.cache_write = Number(row.cacheWrite);
    out[row.model.trim()] = entry;
  }
  return Object.keys(out).length === 0 ? '' : JSON.stringify(out);
}

export function ModelPriceTable({
  t,
  rows,
  onChange,
  valid,
}: Readonly<{
  t: Translation;
  rows: ModelPriceRow[];
  onChange: (rows: ModelPriceRow[]) => void;
  valid: boolean;
}>) {
  function update(index: number, patch: Partial<ModelPriceRow>) {
    onChange(rows.map((row, i) => (i === index ? { ...row, ...patch } : row)));
  }
  const columns: Array<{
    key: (typeof ENTRY_FIELDS)[number];
    label: string;
    numeric: boolean;
  }> = [
    { key: 'model', label: t.settingsModelPricesModel, numeric: false },
    { key: 'input', label: t.settingsModelPricesInput, numeric: true },
    { key: 'output', label: t.settingsModelPricesOutput, numeric: true },
    { key: 'cacheRead', label: t.settingsModelPricesCacheRead, numeric: true },
    { key: 'cacheWrite', label: t.settingsModelPricesCacheWrite, numeric: true },
  ];
  return (
    <Stack spacing={2}>
      <FormHelperText sx={{ ml: 0 }}>{t.settingsModelPricesHelp}</FormHelperText>
      {rows.map((row, index) => (
        <Box key={row.id} sx={{ display: 'flex', gap: 1.5, alignItems: 'flex-start' }}>
          {columns.map((col) => (
            <Field
              key={col.key}
              id={`system-model-price-${index}-${col.key}`}
              type={col.numeric ? 'number' : 'text'}
              label={col.label}
              value={row[col.key]}
              onChange={(event) => update(index, { [col.key]: event.target.value })}
              inputProps={col.numeric ? { min: 0, step: 'any' } : undefined}
              sx={col.numeric ? undefined : { flex: 2 }}
            />
          ))}
          <Button
            type="button"
            size="small"
            onClick={() => onChange(rows.filter((_, i) => i !== index))}
            sx={{ mt: 1 }}
          >
            {t.settingsModelPricesRemove}
          </Button>
        </Box>
      ))}
      {!valid && (
        <FormHelperText error sx={{ ml: 0 }}>
          {t.settingsModelPricesInvalid}
        </FormHelperText>
      )}
      <Box>
        <Button type="button" size="small" onClick={() => onChange([...rows, emptyRow()])}>
          {t.settingsModelPricesAdd}
        </Button>
      </Box>
    </Stack>
  );
}

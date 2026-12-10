// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Renders a source type's config_fields or target_fields generically from the
// descriptors the storage agents report: an enum is a select, every other
// kind (string, url, host_list, pattern) a text field. The gateway validates
// the values against the same descriptors; this form only shapes the input.

import { Stack } from '@mui/material';
import type { MirrorField } from '../../api';
import type { Translation } from '../shared/types';
import { Field } from '../shared/Field';
import { SelectField } from '../shared/SelectField';

// The values a form starts with: the given values, else each field's default.
export function descriptorDefaults(
  fields: readonly MirrorField[],
  values: Record<string, string> = {},
): Record<string, string> {
  const out: Record<string, string> = {};
  for (const f of fields) {
    out[f.name] = values[f.name] ?? f.default ?? '';
  }
  return out;
}

// The request map: the trimmed non-empty values of the given fields only.
export function descriptorValues(
  fields: readonly MirrorField[],
  values: Record<string, string>,
): Record<string, string> {
  const out: Record<string, string> = {};
  for (const f of fields) {
    const v = (values[f.name] ?? '').trim();
    if (v !== '') out[f.name] = v;
  }
  return out;
}

// Fields of several types merged by name (the first descriptor of a name wins),
// in first-seen order.
export function mergeDescriptorFields(lists: readonly (readonly MirrorField[])[]): MirrorField[] {
  const out: MirrorField[] = [];
  for (const list of lists) {
    for (const f of list) {
      if (!out.some((o) => o.name === f.name)) out.push(f);
    }
  }
  return out;
}

function helperText(f: MirrorField, t: Translation): string | undefined {
  if (f.kind === 'host_list') return t.mirrorFieldHostListHelp;
  if (f.kind === 'url') return t.mirrorFieldUrlHelp;
  if (f.kind === 'pattern' && f.pattern) return t.mirrorFieldPatternHelp(f.pattern);
  return undefined;
}

export function DescriptorForm({
  idPrefix,
  fields,
  values,
  onChange,
  t,
}: Readonly<{
  idPrefix: string;
  fields: readonly MirrorField[];
  values: Record<string, string>;
  onChange: (next: Record<string, string>) => void;
  t: Translation;
}>) {
  const set = (name: string, v: string) => onChange({ ...values, [name]: v });
  return (
    <Stack spacing={2}>
      {fields.map((f) => {
        const id = `${idPrefix}-${f.name}`;
        const value = values[f.name] ?? '';
        if (f.kind === 'enum') {
          return (
            <SelectField
              key={f.name}
              id={id}
              label={f.name}
              required={f.required}
              value={value}
              onChange={(e) => set(f.name, e.target.value)}
            >
              {!f.required && <option value="">{t.mirrorFieldNone}</option>}
              {(f.enum ?? []).map((v) => (
                <option key={v} value={v}>
                  {v}
                </option>
              ))}
            </SelectField>
          );
        }
        return (
          <Field
            key={f.name}
            id={id}
            label={f.name}
            required={f.required}
            value={value}
            onChange={(e) => set(f.name, e.target.value)}
            helperText={helperText(f, t)}
          />
        );
      })}
    </Stack>
  );
}

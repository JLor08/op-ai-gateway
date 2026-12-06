// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useMemo } from 'react';
import type { CompareModel } from '../api';
import type { Translation } from './shared/types';
import { SearchableSelect, type SearchableOption } from './shared/SearchableSelect';

// The Activity toolbar's "compare with API model" picker: a searchable select
// (the price table lists about 245 models) with an "Off" entry first. `value` is
// a price-table model id, or '' for off; clearing the field is off as well. A
// value the list does not hold is still offered and shown under its id, so the
// picker never looks unset while a model is active (the model list failed to
// load, or has not loaded yet); a stored preference the loaded list no longer
// holds is what the container falls back to off (see Activity).
export function CompareModelSelect({
  t,
  value,
  onChange,
  models,
}: Readonly<{
  t: Translation;
  value: string;
  onChange: (id: string) => void;
  models: readonly CompareModel[];
}>) {
  const options = useMemo<SearchableOption[]>(() => {
    const listed = models.map((m) => ({ value: m.id, label: m.id }));
    const active =
      value !== '' && !models.some((m) => m.id === value) ? [{ value, label: value }] : [];
    return [{ value: '', label: t.compareModelOff }, ...active, ...listed];
  }, [models, value, t.compareModelOff]);
  return (
    <SearchableSelect
      id="activity-compare-model"
      label={t.compareModelLabel}
      value={value}
      options={options}
      onChange={onChange}
    />
  );
}

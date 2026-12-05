// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useMemo } from 'react';
import type { CompareModel } from '../api';
import type { Translation } from './shared/types';
import { SearchableSelect, type SearchableOption } from './shared/SearchableSelect';

// The Activity toolbar's "compare with API model" picker: a searchable select
// (the price table lists about 245 models) with an "Off" entry first. `value` is
// a price-table model id, or '' for off; clearing the field is off as well. A
// value the list does not hold shows an empty field -- the container is what
// falls such a stored preference back to off (see Activity).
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
  const options = useMemo<SearchableOption[]>(
    () => [
      { value: '', label: t.compareModelOff },
      ...models.map((m) => ({ value: m.id, label: m.id })),
    ],
    [models, t.compareModelOff],
  );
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

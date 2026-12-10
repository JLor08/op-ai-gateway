// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  DescriptorForm,
  descriptorDefaults,
  descriptorValues,
  mergeDescriptorFields,
} from './DescriptorForm';
import { messages } from '../../i18n';
import { pypiType } from './__fixtures__/mirrorFixtures';

const t = messages.en;
afterEach(cleanup);

describe('DescriptorForm', () => {
  it('renders an enum as a select (with "none" when optional) and other kinds as text', () => {
    const onChange = vi.fn();
    render(
      <DescriptorForm
        idPrefix="f"
        fields={pypiType.target_fields}
        values={descriptorDefaults(pypiType.target_fields)}
        onChange={onChange}
        t={t}
      />,
    );
    fireEvent.mouseDown(screen.getByRole('combobox', { name: /manylinux/ }));
    expect(screen.getAllByRole('option').map((o) => o.textContent)).toEqual([
      t.mirrorFieldNone,
      '2_17',
      '2_28',
    ]);
    fireEvent.click(screen.getByRole('option', { name: '2_17' }));
    expect(onChange).toHaveBeenLastCalledWith({
      platform: '',
      python_version: '',
      manylinux: '2_17',
    });
    const py = screen.getByLabelText(/^python_version/);
    expect(screen.getByText(t.mirrorFieldPatternHelp('3\\.[0-9]{1,2}'))).toBeInTheDocument();
    fireEvent.change(py, { target: { value: '3.11' } });
    expect(onChange).toHaveBeenLastCalledWith({
      platform: '',
      python_version: '3.11',
      manylinux: '2_28',
    });
  });

  it('starts from the values, else the defaults, and sends trimmed non-empty values only', () => {
    expect(descriptorDefaults(pypiType.target_fields, { platform: 'linux-aarch64' })).toEqual({
      platform: 'linux-aarch64',
      python_version: '',
      manylinux: '2_28',
    });
    expect(
      descriptorValues(pypiType.target_fields, {
        platform: ' linux-x86_64 ',
        python_version: '',
        manylinux: '2_28',
        stray: 'x',
      }),
    ).toEqual({ platform: 'linux-x86_64', manylinux: '2_28' });
  });

  it('merges the fields of several types by name, first one wins', () => {
    const merged = mergeDescriptorFields([
      pypiType.target_fields,
      [
        { name: 'platform', kind: 'string', required: false },
        { name: 'arch', kind: 'string', required: false },
      ],
    ]);
    expect(merged.map((f) => `${f.name}:${f.kind}`)).toEqual([
      'platform:enum',
      'python_version:pattern',
      'manylinux:enum',
      'arch:string',
    ]);
  });
});

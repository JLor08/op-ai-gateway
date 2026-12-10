// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Shared test data of the mirror component tests: the pypi type descriptor as
// the storage agent's adapter reports it.

import type { MirrorType } from '../../../api';

export const pypiType: MirrorType = {
  type: 'pypi',
  adapter_version: 1,
  tool: 'uv',
  config_fields: [{ name: 'base_url', kind: 'url', required: true }],
  target_fields: [
    {
      name: 'platform',
      kind: 'enum',
      required: true,
      enum: ['linux-x86_64', 'linux-aarch64'],
    },
    { name: 'python_version', kind: 'pattern', required: true, pattern: String.raw`3\.[0-9]{1,2}` },
    { name: 'manylinux', kind: 'enum', required: false, enum: ['2_17', '2_28'], default: '2_28' },
  ],
  presets: [
    {
      name: 'pypi',
      config: { base_url: 'https://pypi.org/simple' },
      redirect_hosts: ['files.pythonhosted.org'],
    },
    {
      name: 'pytorch-cu128',
      config: { base_url: 'https://download.pytorch.org/whl/cu128' },
      redirect_hosts: ['download.pytorch.org'],
      variant_group: 'pytorch',
    },
  ],
};

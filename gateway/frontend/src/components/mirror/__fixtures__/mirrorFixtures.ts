// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Shared test data of the mirror component tests: the pypi type descriptor as
// the storage agent's adapter reports it.

import type { MirrorType } from '../../../api';

export const pypiType: MirrorType = {
  type: 'pypi',
  adapter_version: 1,
  tool: 'uv',
  primary: true,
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

// The huggingface type: a primary-capable source type with no target fields.
export const hfType: MirrorType = {
  type: 'huggingface',
  adapter_version: 1,
  primary: true,
  config_fields: [{ name: 'endpoint', kind: 'url', required: true }],
  target_fields: [],
  presets: [
    {
      name: 'hf',
      config: { endpoint: 'https://huggingface.co' },
      redirect_hosts: ['*.hf.co'],
    },
  ],
};

// The files type: unverified (no real-client check yet), no primary.
export const filesType: MirrorType = {
  type: 'files',
  adapter_version: 1,
  unverified: true,
  config_fields: [{ name: 'base_url', kind: 'url', required: true }],
  target_fields: [],
  presets: [
    {
      name: 'github',
      config: { base_url: 'https://github.com' },
      redirect_hosts: ['*.githubusercontent.com'],
    },
  ],
};

// The apt type: no primary, a codename target.
export const aptType: MirrorType = {
  type: 'apt',
  adapter_version: 1,
  config_fields: [{ name: 'base_url', kind: 'url', required: true }],
  target_fields: [{ name: 'codename', kind: 'pattern', required: true, pattern: '[a-z]+' }],
  presets: [],
};

// The oci type: its own port, a platform target field with a default.
export const ociType: MirrorType = {
  type: 'oci',
  adapter_version: 1,
  own_port: true,
  config_fields: [{ name: 'base_url', kind: 'url', required: true }],
  target_fields: [
    { name: 'oci_platform', kind: 'string', required: false, default: 'linux/amd64' },
  ],
  presets: [],
};

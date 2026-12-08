// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { packageNameFromArchive } from './storagePackageName';

describe('packageNameFromArchive', () => {
  it('splits a llama.cpp release name', () => {
    expect(packageNameFromArchive('llama-b6100-bin-ubuntu-x64.zip')).toEqual({
      name: 'llama',
      version: 'b6100-bin-ubuntu-x64',
      format: 'zip',
    });
  });
  it('splits a tar.gz at the digit', () => {
    expect(packageNameFromArchive('sd-server-1.2.3.tar.gz')).toEqual({
      name: 'sd-server',
      version: '1.2.3',
      format: 'tar.gz',
    });
  });
  it('leaves the version empty without a split point', () => {
    expect(packageNameFromArchive('audio.cpp.zip')).toEqual({
      name: 'audio.cpp',
      version: '',
      format: 'zip',
    });
  });
  it('refuses other suffixes', () => {
    expect(packageNameFromArchive('x.tgz')).toBeNull();
  });
  it('reads an upper-case suffix', () => {
    expect(packageNameFromArchive('tool-v2.ZIP')?.format).toBe('zip');
  });
});

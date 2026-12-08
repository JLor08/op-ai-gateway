// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { formatBytes, formatDiskBytes } from './formatBytes';

describe('formatBytes', () => {
  it('uses binary units', () => {
    expect(formatBytes(512)).toBe('512 B');
    expect(formatBytes(1536)).toBe('1.50 KiB');
    expect(formatBytes(200 * 1024 ** 2)).toBe('200.0 MiB');
  });
});

describe('formatDiskBytes', () => {
  it('renders GiB below 1024 GiB and TiB from there on', () => {
    expect(formatDiskBytes(0)).toBe('0.0 GiB');
    expect(formatDiskBytes(512 * 1024 ** 3)).toBe('512.0 GiB');
    expect(formatDiskBytes(1024 ** 4)).toBe('1.0 TiB');
    expect(formatDiskBytes(2.5 * 1024 ** 4)).toBe('2.5 TiB');
  });
});

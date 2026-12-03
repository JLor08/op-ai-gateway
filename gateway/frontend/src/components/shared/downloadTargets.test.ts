// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, it, expect } from 'vitest';
import { detectClientTarget, pickTarget, targetKey, targetLabel } from './downloadTargets';

const mac = 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 Safari/605.1.15';

describe('detectClientTarget', () => {
  it('maps macOS to darwin-arm64 by default (Safari/Chrome report Intel)', () => {
    expect(detectClientTarget({ userAgent: mac, platform: 'MacIntel' })).toBe('darwin-arm64');
    expect(
      detectClientTarget({ userAgent: mac, platform: '', userAgentData: { platform: 'macOS' } }),
    ).toBe('darwin-arm64');
  });
  it('maps macOS to darwin-amd64 when the UA says Intel explicitly', () => {
    expect(detectClientTarget({ userAgent: `${mac} x86_64`, platform: 'MacIntel' })).toBe(
      'darwin-amd64',
    );
  });
  it('maps Windows x64 and ARM64', () => {
    expect(
      detectClientTarget({
        userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120',
        platform: 'Win32',
      }),
    ).toBe('windows-amd64');
    expect(
      detectClientTarget({
        userAgent: 'Mozilla/5.0 (Windows NT 10.0; ARM64) Chrome/120',
        platform: 'Win32',
      }),
    ).toBe('windows-arm64');
  });
  it('maps Linux and returns null for unknown', () => {
    expect(
      detectClientTarget({
        userAgent: 'Mozilla/5.0 (X11; Linux x86_64)',
        platform: 'Linux x86_64',
      }),
    ).toBe('linux-amd64');
    expect(detectClientTarget({ userAgent: 'curl/8', platform: '' })).toBeNull();
  });
});

describe('target labels', () => {
  it('builds key and label', () => {
    expect(targetKey({ os: 'darwin', arch: 'arm64' })).toBe('darwin-arm64');
    expect(targetLabel({ os: 'darwin', arch: 'arm64' })).toBe('macOS (ARM64)');
  });
});

describe('pickTarget', () => {
  const list = [
    { os: 'darwin', arch: 'amd64' },
    { os: 'linux', arch: 'amd64' },
    { os: 'windows', arch: 'amd64' },
  ];
  it('prefers the exact build, then same-OS amd64, then the first', () => {
    expect(pickTarget('linux-amd64', list)).toBe('linux-amd64');
    expect(pickTarget('windows-arm64', list)).toBe('windows-amd64');
    expect(pickTarget('darwin-arm64', list)).toBe('darwin-amd64');
    expect(pickTarget(null, list)).toBe('darwin-amd64');
    expect(pickTarget('freebsd-arm64', list)).toBe('darwin-amd64');
  });
});

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// os-arch labels and client detection shared by the download sections.
export const OS_LABEL: Record<string, string> = {
  linux: 'Linux',
  darwin: 'macOS',
  windows: 'Windows',
};
export const ARCH_LABEL: Record<string, string> = { amd64: 'x86-64', arm64: 'ARM64' };

export function targetKey(b: { os: string; arch: string }) {
  return `${b.os}-${b.arch}`;
}
export function targetLabel(b: { os: string; arch: string }) {
  return `${OS_LABEL[b.os] ?? b.os} (${ARCH_LABEL[b.arch] ?? b.arch})`;
}

type ClientNav = Pick<Navigator, 'userAgent' | 'platform'> & {
  userAgentData?: { platform?: string };
};

// detectClientTarget guesses the download target of the browser's machine.
// Browsers on Apple Silicon still report "Intel Mac", so macOS defaults to
// arm64 unless the UA names x86_64 explicitly.
export function detectClientTarget(nav: ClientNav): string | null {
  const ua = nav.userAgent ?? '';
  const platform = `${nav.userAgentData?.platform ?? ''} ${nav.platform ?? ''}`;
  if (/mac/i.test(platform) || /Macintosh|Mac OS X/.test(ua)) {
    return /x86_64|x64/i.test(ua) ? 'darwin-amd64' : 'darwin-arm64';
  }
  if (/win/i.test(platform) || /Windows/.test(ua)) {
    return /ARM64/i.test(ua) ? 'windows-arm64' : 'windows-amd64';
  }
  if (/linux/i.test(platform) || /Linux|X11/.test(ua)) return 'linux-amd64';
  return null;
}

// pickTarget chooses the download target for a detected client: the exact build,
// else the same OS's amd64 build (runs under emulation on ARM), else the first.
export function pickTarget(
  detected: string | null,
  list: ReadonlyArray<{ os: string; arch: string }>,
): string {
  const keys = list.map(targetKey);
  if (detected && keys.includes(detected)) return detected;
  const os = detected?.split('-')[0];
  const fallback = `${os}-amd64`;
  if (os && keys.includes(fallback)) return fallback;
  return keys[0] ?? '';
}

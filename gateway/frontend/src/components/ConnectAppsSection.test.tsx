// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, it, expect, afterEach, beforeEach, vi } from 'vitest';
import { render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react';
import { ConnectAppsSection } from './ConnectAppsSection';
import { ToastProvider } from './shared/ToastProvider';
import { messages } from '../i18n';
import { PortalApiError } from '../api';

const t = messages.de;

function readBuffer(blob: Blob) {
  return new Promise<ArrayBuffer>((resolve, reject) => {
    const reader = new FileReader();
    reader.onerror = () => reject(reader.error);
    reader.onload = () => resolve(reader.result as ArrayBuffer);
    reader.readAsArrayBuffer(blob);
  });
}

const entry = (os: string, arch: string) => ({
  os,
  arch,
  filename: `gateway-connect-${os}-${arch}${os === 'windows' ? '.exe' : ''}`,
  size: 5 * 1048576,
  sha256: 'a'.repeat(64),
});
const allBinaries = [
  entry('darwin', 'arm64'),
  entry('darwin', 'amd64'),
  entry('linux', 'amd64'),
  entry('windows', 'amd64'),
];

function makeApi(overrides: Record<string, unknown> = {}) {
  return {
    connectBinaries: vi.fn(async () => ({
      version: '1.2.3',
      go_version: 'go1.26',
      built_at: '2026-12-01T10:00:00Z',
      binaries: allBinaries,
      gateway_url: 'https://gw.example.test',
    })),
    downloadConnectBinary: vi.fn(async () => new Blob([new Uint8Array([1, 2, 3])])),
    downloadConnectConfig: vi.fn(async () => new Blob(['{"gateway_url":"x"}'])),
    ...overrides,
  };
}

function renderSection(api: ReturnType<typeof makeApi>) {
  return render(
    <ToastProvider>
      <ConnectAppsSection t={t} api={api} />
    </ToastProvider>,
  );
}

function setUserAgent(ua: string, platform: string) {
  vi.spyOn(window.navigator, 'userAgent', 'get').mockReturnValue(ua);
  vi.spyOn(window.navigator, 'platform', 'get').mockReturnValue(platform);
}
const macUA = 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15';

beforeEach(() => setUserAgent(macUA, 'MacIntel'));
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe('ConnectAppsSection', () => {
  it('preselects the detected macOS target and shows curl first', async () => {
    renderSection(makeApi());
    const curl = await screen.findByTestId('connect-curl');
    expect(curl.textContent).toContain(
      'https://gw.example.test/api/connect/v1/download/darwin-arm64',
    );
    expect(screen.getByRole('combobox', { name: t.agentDownloadSelectSystem })).toHaveTextContent(
      'macOS (ARM64)',
    );
    const button = screen.getByRole('button', { name: t.connectDownloadProgram });
    // curl block precedes the (secondary) browser download button in the DOM
    expect(curl.compareDocumentPosition(button) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getByText(/Dennoch öffnen/)).toBeInTheDocument();
    // The hint names the file the browser download is saved as.
    expect(screen.getByText(/chmod \+x gateway-connect`/)).toBeInTheDocument();
    expect(screen.getByText(/xattr -d com.apple.quarantine gateway-connect`/)).toBeInTheDocument();
  });

  it('curl and PowerShell commands read the token hidden and never contain one', async () => {
    setUserAgent('Mozilla/5.0 (X11; Linux x86_64)', 'Linux x86_64');
    const { unmount } = renderSection(makeApi());
    const curl = await screen.findByTestId('connect-curl');
    expect(curl.textContent).toBe(
      "(printf 'API-Token: '; stty -echo; read -r T; stty echo; echo; printf 'Authorization: Bearer %s\\n' \"$T\" | curl -fL -H @- https://gw.example.test/api/connect/v1/download/linux-amd64 -o gateway-connect && printf 'Authorization: Bearer %s\\n' \"$T\" | curl -fL -H @- https://gw.example.test/api/connect/v1/download/config -o gateway-connect.json && chmod +x gateway-connect) && ./gateway-connect",
    );
    expect(curl.textContent).not.toMatch(/sk-|<API-TOKEN>/);
    expect(screen.queryByText(/xattr/)).toBeNull();
    expect(screen.getByText(t.connectTerminalLabel)).toBeInTheDocument();
    unmount();

    setUserAgent('Mozilla/5.0 (Windows NT 10.0; Win64; x64)', 'Win32');
    renderSection(makeApi());
    const ps = await screen.findByTestId('connect-curl');
    expect(ps.textContent).toBe(
      "& { $ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; $s=Read-Host 'API-Token' -AsSecureString; $h=@{Authorization='Bearer '+[Net.NetworkCredential]::new('',$s).Password}; iwr -UseBasicParsing -Headers $h https://gw.example.test/api/connect/v1/download/windows-amd64 -OutFile gateway-connect.exe; iwr -UseBasicParsing -Headers $h https://gw.example.test/api/connect/v1/download/config -OutFile gateway-connect.json; .\\gateway-connect.exe }",
    );
    expect(ps.textContent).not.toMatch(/<API-TOKEN>/);
    expect(screen.getByText(/Trotzdem ausführen/)).toBeInTheDocument();
  });

  it('omits the config download from both commands without gateway_url', async () => {
    const noUrl = () =>
      makeApi({
        connectBinaries: vi.fn(async () => ({
          version: '1',
          go_version: 'go',
          built_at: '2026-12-01T10:00:00Z',
          binaries: allBinaries,
          gateway_url: '',
        })),
      });
    const base = `${window.location.origin}/api/connect/v1/download`;
    setUserAgent('Mozilla/5.0 (X11; Linux x86_64)', 'Linux x86_64');
    const { unmount } = renderSection(noUrl());
    expect((await screen.findByTestId('connect-curl')).textContent).toBe(
      `(printf 'API-Token: '; stty -echo; read -r T; stty echo; echo; printf 'Authorization: Bearer %s\\n' "$T" | curl -fL -H @- ${base}/linux-amd64 -o gateway-connect && chmod +x gateway-connect) && ./gateway-connect`,
    );
    unmount();

    setUserAgent('Mozilla/5.0 (Windows NT 10.0; Win64; x64)', 'Win32');
    renderSection(noUrl());
    expect((await screen.findByTestId('connect-curl')).textContent).toBe(
      `& { $ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; $s=Read-Host 'API-Token' -AsSecureString; $h=@{Authorization='Bearer '+[Net.NetworkCredential]::new('',$s).Password}; iwr -UseBasicParsing -Headers $h ${base}/windows-amd64 -OutFile gateway-connect.exe; .\\gateway-connect.exe }`,
    );
  });

  it('hides config download and shows notice without gateway_url', async () => {
    const api = makeApi({
      connectBinaries: vi.fn(async () => ({
        version: '1',
        go_version: 'go',
        built_at: '2026-12-01T10:00:00Z',
        binaries: allBinaries,
        gateway_url: '',
      })),
    });
    renderSection(api);
    await screen.findByTestId('connect-curl');
    expect(screen.queryByRole('button', { name: t.connectDownloadConfig })).toBeNull();
    expect(screen.getByText(t.connectNoGatewayUrl)).toBeInTheDocument();
    expect(screen.getByTestId('connect-curl').textContent).toContain(
      `${window.location.origin}/api/connect/v1/download/darwin-arm64`,
    );
  });

  it('shows empty state when no binaries', async () => {
    renderSection(
      makeApi({
        connectBinaries: vi.fn(async () => ({
          version: '',
          go_version: '',
          built_at: '',
          binaries: [],
          gateway_url: '',
        })),
      }),
    );
    expect(await screen.findByText(t.connectEmpty)).toBeInTheDocument();
    expect(screen.queryByTestId('connect-curl')).toBeNull();
  });

  it('saves browser downloads as gateway-connect(.exe)', async () => {
    const names: string[] = [];
    Object.assign(URL, { createObjectURL: vi.fn(() => 'blob:x'), revokeObjectURL: vi.fn() });
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (
      this: HTMLAnchorElement,
    ) {
      names.push(this.download);
    });
    const { unmount } = renderSection(makeApi());
    await screen.findByTestId('connect-curl');
    fireEvent.click(screen.getByRole('button', { name: t.connectDownloadProgram }));
    fireEvent.click(screen.getByRole('button', { name: t.connectDownloadConfig }));
    await waitFor(() => expect(names).toEqual(['gateway-connect', 'gateway-connect.json']));
    unmount();

    setUserAgent('Mozilla/5.0 (Windows NT 10.0; Win64; x64)', 'Win32');
    renderSection(makeApi());
    await screen.findByTestId('connect-curl');
    fireEvent.click(screen.getByRole('button', { name: t.connectDownloadProgram }));
    await waitFor(() =>
      expect(names).toEqual(['gateway-connect', 'gateway-connect.json', 'gateway-connect.exe']),
    );
  });

  it('downloads binary and config through the api', async () => {
    const created: Blob[] = [];
    const createObjectURL = vi.fn((b: Blob) => {
      created.push(b);
      return 'blob:x';
    });
    Object.assign(URL, { createObjectURL, revokeObjectURL: vi.fn() });
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    const api = makeApi();
    renderSection(api);
    await screen.findByTestId('connect-curl');

    fireEvent.click(screen.getByRole('button', { name: t.connectDownloadProgram }));
    await waitFor(() => expect(api.downloadConnectBinary).toHaveBeenCalledWith('darwin-arm64'));
    fireEvent.click(screen.getByRole('button', { name: t.connectDownloadConfig }));
    await waitFor(() => expect(api.downloadConnectConfig).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(created).toHaveLength(2));
    expect(created[0]!.size).toBe(3);
    expect(new Uint8Array(await readBuffer(created[0]!))).toEqual(new Uint8Array([1, 2, 3]));
    expect(new TextDecoder().decode(await readBuffer(created[1]!))).toBe('{"gateway_url":"x"}');
  });

  it('shows the error, not the empty text, when the manifest fails', async () => {
    renderSection(
      makeApi({
        connectBinaries: vi.fn(async () => {
          throw new PortalApiError(500, 'request.failed', 'boom');
        }),
      }),
    );
    expect(await screen.findByText(/boom|request/i)).toBeInTheDocument();
    expect(screen.queryByText(t.connectEmpty)).toBeNull();
  });

  it('renders nothing on 403', async () => {
    const api = makeApi({
      connectBinaries: vi.fn(async () => {
        throw new PortalApiError(403, 'auth.forbidden', 'no');
      }),
    });
    renderSection(api);
    await waitFor(() => expect(api.connectBinaries).toHaveBeenCalled());
    await waitFor(() => expect(screen.queryByText(t.connectHeading)).toBeNull());
    expect(screen.queryByText(t.connectEmpty)).toBeNull();
  });

  it('falls back to the same-OS amd64 build when the detected one is missing', async () => {
    setUserAgent('Mozilla/5.0 (Windows NT 10.0; ARM64)', 'Win32');
    renderSection(makeApi());
    const curl = await screen.findByTestId('connect-curl');
    expect(curl.textContent).toContain('/download/windows-amd64');
  });
});

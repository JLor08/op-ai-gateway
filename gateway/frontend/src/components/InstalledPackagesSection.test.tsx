// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { InstalledPackagesSection } from './InstalledPackagesSection';
import { messages } from '../i18n';
import { formatDate } from './shared/format';
import { PortalApiError } from '../api';
import type { InstalledPackage, InstalledPackages, StorageJob } from '../api';

const t = messages.de;
afterEach(cleanup);

const noSleep = () => Promise.resolve();

const pkg = (over: Partial<InstalledPackage> = {}): InstalledPackage => ({
  install_job_id: 'ij1',
  package_id: 'pk1',
  kind: 'binary',
  category: '',
  name: 'llama-server',
  version: 'b4000',
  digest: 'abc',
  path: '/opt/install/bin/llama-server/b4000/llama-server',
  files: 3,
  bytes: 2048,
  installed_at: '2026-12-01T10:00:00Z',
  target: 'native',
  snapshot_digest: '',
  install_snapshot_digest: '',
  state_changed: false,
  ...over,
});

const list = (over: Partial<InstalledPackages> = {}): InstalledPackages => ({
  supported: true,
  allow_installed_binaries: true,
  packages: [pkg()],
  ...over,
});

const job = (over: Partial<StorageJob> = {}): StorageJob =>
  ({
    id: 'dj1',
    kind: 'delete_installed',
    state: 'running',
    error_code: '',
    error_message: '',
    ...over,
  }) as StorageJob;

function setup(over: Record<string, unknown> = {}, sleep = noSleep) {
  const api = {
    listInstalledPackages: vi.fn(async () => list()),
    deleteInstalledPackage: vi.fn(async () => job()),
    ...over,
  };
  render(<InstalledPackagesSection t={t} api={api as never} serverId="s1" sleep={sleep} />);
  return api;
}

describe('InstalledPackagesSection', () => {
  it('lists packages with their absolute path', async () => {
    setup();
    expect(
      await screen.findByText('/opt/install/bin/llama-server/b4000/llama-server'),
    ).toBeTruthy();
    expect(screen.getByText('b4000')).toBeTruthy();
    expect(screen.queryByText(t.installedPackagesOptInBanner)).toBeNull();
  });

  it('copies the path to the clipboard', async () => {
    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    setup();
    fireEvent.click(await screen.findByRole('button', { name: /Pfad kopieren/ }));
    await waitFor(() =>
      expect(writeText).toHaveBeenCalledWith('/opt/install/bin/llama-server/b4000/llama-server'),
    );
  });

  it('confirms before deleting and calls the API', async () => {
    const api = setup();
    fireEvent.click(await screen.findByRole('button', { name: /^Löschen: / }));
    const dlg = await screen.findByRole('dialog');
    expect(
      within(dlg).getByText(/nur Dateien gelöscht, die der Agent selbst installiert/),
    ).toBeTruthy();
    expect(api.deleteInstalledPackage).not.toHaveBeenCalled();
    fireEvent.click(within(dlg).getByRole('button', { name: t.installedPackagesDelete }));
    await waitFor(() => expect(api.deleteInstalledPackage).toHaveBeenCalledWith('s1', 'ij1'));
  });

  it('shows a running delete (queued too) and polls until it is done', async () => {
    const running = list({ packages: [pkg({ delete_job: job({ state: 'queued' }) })] });
    const fn = vi
      .fn()
      .mockResolvedValueOnce(running)
      .mockRejectedValueOnce(new Error('boom'))
      .mockResolvedValueOnce(running)
      .mockResolvedValue(list({ packages: [] }));
    // The first wait is held so the running state can be observed.
    let release: () => void = () => undefined;
    let first = true;
    const sleep = () => {
      if (!first) return Promise.resolve();
      first = false;
      return new Promise<void>((r) => {
        release = r;
      });
    };
    setup({ listInstalledPackages: fn }, sleep);
    expect(await screen.findByText(t.installedPackagesDeleting)).toBeTruthy();
    release();
    expect(await screen.findByText(t.installedPackagesNone)).toBeTruthy();
    expect(fn).toHaveBeenCalledTimes(4);
  });

  it('keeps polling after a finished delete until the row is gone', async () => {
    const done = list({ packages: [pkg({ delete_job: undefined })] });
    const fn = vi
      .fn()
      .mockResolvedValueOnce(done)
      .mockResolvedValueOnce(done)
      .mockResolvedValueOnce(done)
      .mockResolvedValue(list({ packages: [] }));
    setup({ listInstalledPackages: fn });
    fireEvent.click(await screen.findByRole('button', { name: /^Löschen: / }));
    fireEvent.click(
      within(await screen.findByRole('dialog')).getByRole('button', {
        name: t.installedPackagesDelete,
      }),
    );
    expect(await screen.findByText(t.installedPackagesNone)).toBeTruthy();
  });

  it('shows a finished delete as done and keeps Delete disabled until the row is gone', async () => {
    const done = list({ packages: [pkg({ delete_job: undefined })] });
    // Every poll after the delete reports the finished delete (no delete_job,
    // row still listed); the wait after it is held so the state can be seen.
    const fn = vi.fn().mockResolvedValue(done);
    let calls = 0;
    let release: () => void = () => undefined;
    const sleep = () => {
      calls++;
      if (calls < 2) return Promise.resolve();
      return new Promise<void>((r) => {
        release = r;
      });
    };
    const api = setup({ listInstalledPackages: fn }, sleep);
    const del = await screen.findByRole('button', { name: /^Löschen: / });
    expect((del as HTMLButtonElement).disabled).toBe(false);
    fireEvent.click(del);
    fireEvent.click(
      within(await screen.findByRole('dialog')).getByRole('button', {
        name: t.installedPackagesDelete,
      }),
    );
    await waitFor(() => expect(api.deleteInstalledPackage).toHaveBeenCalledTimes(1));
    expect(await screen.findByText(t.installedPackagesDeleted)).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    const after = screen.getByRole('button', { name: /^Löschen: / }) as HTMLButtonElement;
    expect(after.disabled).toBe(true);
    fireEvent.click(after);
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(api.deleteInstalledPackage).toHaveBeenCalledTimes(1);
    fn.mockResolvedValue(list({ packages: [] }));
    release();
    expect(await screen.findByText(t.installedPackagesNone)).toBeTruthy();
  });

  it('shows the package-in-use refusal inline', async () => {
    setup({
      listInstalledPackages: vi.fn(async () =>
        list({
          packages: [
            pkg({
              delete_job: job({ state: 'failed', error_code: 'install.package_in_use' }),
            }),
          ],
        }),
      ),
    });
    expect(
      await screen.findByText(`${t.installedPackagesDeleteFailed}: ${t.errorInstallPackageInUse}`),
    ).toBeTruthy();
  });

  it('shows a delete API error', async () => {
    setup({
      deleteInstalledPackage: vi.fn(async () => {
        throw new PortalApiError(409, 'storage.installed_packages_unsupported', 'x');
      }),
    });
    fireEvent.click(await screen.findByRole('button', { name: /^Löschen: / }));
    fireEvent.click(
      within(await screen.findByRole('dialog')).getByRole('button', {
        name: t.installedPackagesDelete,
      }),
    );
    expect(
      await screen.findByText(
        `storage.installed_packages_unsupported: ${t.errorStorageInstalledPackagesUnsupported}`,
      ),
    ).toBeTruthy();
  });

  it('shows the opt-in banner only when the opt-in is off', async () => {
    setup({
      listInstalledPackages: vi.fn(async () => list({ allow_installed_binaries: false })),
    });
    expect(await screen.findByText(t.installedPackagesOptInBanner)).toBeTruthy();
  });

  it('shows the too-old note for an unsupported agent', async () => {
    setup({
      listInstalledPackages: vi.fn(async () =>
        list({ supported: false, allow_installed_binaries: false, packages: [] }),
      ),
    });
    expect(await screen.findByText(t.installedPackagesUnsupported)).toBeTruthy();
    expect(screen.queryByText(t.installedPackagesOptInBanner)).toBeNull();
  });

  it('shows the install disk usage from the perf data', async () => {
    const gib = 1024 ** 3;
    setup({
      serverPerfHistory: vi.fn(async () => ({
        points: [
          {
            disks: [
              {
                volume: 'D:',
                dirs: ['install_binaries'],
                total_bytes: 100 * gib,
                free_bytes: 40 * gib,
              },
              { volume: 'E:', dirs: ['storage_models'], total_bytes: 9 * gib, free_bytes: gib },
            ],
          },
        ],
      })),
    });
    expect(await screen.findByText(t.installedPackagesDisk('40.0 GiB', '100.0 GiB'))).toBeTruthy();
    expect(screen.getAllByTestId('installed-disk')).toHaveLength(1);
  });
  it('shows the install target of each package', async () => {
    setup({
      listInstalledPackages: vi.fn(async () =>
        list({
          packages: [
            pkg(),
            pkg({ install_job_id: 'ij2', target: 'wsl:Ubuntu-24.04', path: '/opt/ai/binaries/x' }),
          ],
        }),
      ),
    });
    const native = await screen.findByTestId('installed-ij1');
    expect(within(native).getByText(t.installedPackagesTargetNative)).toBeInTheDocument();
    const wsl = screen.getByTestId('installed-ij2');
    expect(within(wsl).getByText('WSL Ubuntu-24.04')).toBeInTheDocument();
    expect(screen.getByText(t.installedPackagesColTarget)).toBeInTheDocument();
    expect(screen.queryByText(t.installedPackagesStateChanged)).toBeNull();
  });

  it('marks a package whose verification failed, with the class and since when in its tooltip', async () => {
    const at = '2026-12-05T08:00:00Z';
    setup({
      listInstalledPackages: vi.fn(async () =>
        list({
          packages: [
            pkg({
              snapshot_digest: 'aa',
              install_snapshot_digest: 'aa',
              state_changed: true,
              verification: { state: 'failed', class: 'file changed', at },
            }),
          ],
        }),
      ),
    });
    const marker = await screen.findByText(t.installedPackagesStateChanged);
    fireEvent.mouseOver(marker);
    const tip = await screen.findByRole('tooltip');
    expect(tip).toHaveTextContent(
      t.installedPackagesVerificationFailed(
        t.installedPackagesVerifyClassFileChanged,
        formatDate(at, ''),
      ),
    );
    expect(tip).not.toHaveTextContent(t.installedPackagesStateDiffers);
  });

  it('says that the state differs from the install when the digests differ', async () => {
    const at = '2026-12-05T08:00:00Z';
    setup({
      listInstalledPackages: vi.fn(async () =>
        list({
          packages: [
            pkg({
              snapshot_digest: 'bb',
              install_snapshot_digest: 'aa',
              state_changed: true,
              verification: { state: 'ok', at },
            }),
          ],
        }),
      ),
    });
    fireEvent.mouseOver(await screen.findByText(t.installedPackagesStateChanged));
    const tip = await screen.findByRole('tooltip');
    expect(tip).toHaveTextContent(t.installedPackagesStateDiffers);
    expect(tip).toHaveTextContent(t.installedPackagesVerificationOk(formatDate(at, '')));
  });

  it('shows an unknown verification class as sent', async () => {
    setup({
      listInstalledPackages: vi.fn(async () =>
        list({
          packages: [
            pkg({
              state_changed: true,
              verification: { state: 'failed', class: 'brand new', at: '2026-12-05T08:00:00Z' },
            }),
          ],
        }),
      ),
    });
    fireEvent.mouseOver(await screen.findByText(t.installedPackagesStateChanged));
    expect(await screen.findByRole('tooltip')).toHaveTextContent('brand new');
  });
});

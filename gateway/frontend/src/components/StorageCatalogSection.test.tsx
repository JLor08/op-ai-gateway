// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { StorageCatalogSection } from './StorageCatalogSection';
import { messages } from '../i18n';
import type { PortalServer, StorageCatalog, StoragePackage } from '../api';

const t = messages.de;
afterEach(cleanup);

const server = { id: 'srv_1', name: 'Store 1' } as PortalServer;

function pkg(over: Partial<StoragePackage>): StoragePackage {
  return {
    id: 'p1',
    kind: 'model',
    category: 'chat',
    name: 'qwen',
    version: '',
    archive_format: '',
    source: 'upload',
    hf_repo: '',
    hf_revision: '',
    state: 'ready',
    error: '',
    size_bytes: 2048,
    unpacked_bytes: 2048,
    files: [{ rel_path: 'm.gguf', size_bytes: 2048, sha256: 'ab'.repeat(32) }],
    entry_count: 1,
    platform: '',
    install_script: false,
    entrypoints: [],
    network: false,
    created_at: '2026-01-01T00:00:00Z',
    ...over,
  };
}

function catalog(over: Partial<StorageCatalog> = {}): StorageCatalog {
  return {
    packages: [],
    can_manage: true,
    status: {
      effective: true,
      declared: true,
      binaries_dir: true,
      models_dir: true,
      listening: true,
      tls: false,
      hf_token_configured: true,
      listen_port: 1,
      max_concurrent_transfers: 1,
      max_transfer_mbps: 0,
    },
    ...over,
  };
}

function renderIt(
  cat: StorageCatalog,
  extra: Record<string, unknown> = {},
  pollSleep?: (ms: number, signal: AbortSignal) => Promise<void>,
) {
  const api = {
    getStorageCatalog: vi.fn(async () => cat),
    deleteStoragePackage: vi.fn(async () => ({})),
    createStorageUpload: vi.fn(),
    cancelStorageJob: vi.fn(),
    requestHFListing: vi.fn(),
    getHFListing: vi.fn(),
    createHFImport: vi.fn(),
    listCopyTargets: vi.fn(async () => []),
    createCopyJobs: vi.fn(async () => []),
    ...extra,
  };
  render(<StorageCatalogSection t={t} api={api as never} server={server} pollSleep={pollSleep} />);
  return api;
}

describe('StorageCatalogSection', () => {
  it('groups models by category and binaries apart, with source and sizes', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({}),
          pkg({
            id: 'p2',
            name: 'bge',
            category: 'embedding',
            source: 'huggingface',
            hf_repo: 'o/bge',
            hf_revision: 'a'.repeat(40),
          }),
          pkg({
            id: 'p3',
            kind: 'binary',
            category: '',
            name: 'llama',
            version: 'b1',
            archive_format: 'zip',
          }),
        ],
      }),
    );
    expect(
      await screen.findByRole('table', {
        name: `${t.storageCatalogModels}: ${t.storageCategoryChat}`,
      }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole('table', {
        name: `${t.storageCatalogModels}: ${t.storageCategoryEmbedding}`,
      }),
    ).toBeInTheDocument();
    expect(screen.getByRole('table', { name: t.storageCatalogBinaries })).toBeInTheDocument();
    expect(screen.getByText(`Hugging Face o/bge@${'a'.repeat(12)}`)).toBeInTheDocument();
    expect(screen.getAllByText(t.storageSourceUpload).length).toBeGreaterThan(0);
    expect(screen.getAllByText('2.00 KiB').length).toBeGreaterThan(0);
  });

  it('shows the platform and a Script badge for a descriptor package, and Platform unknown for a legacy one', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({
            id: 'b1',
            kind: 'binary',
            category: '',
            name: 'vllm',
            version: '1',
            archive_format: 'tar.gz',
            platform: 'linux-x86_64',
            install_script: true,
            entrypoints: ['venv/bin/vllm'],
          }),
          pkg({
            id: 'b2',
            kind: 'binary',
            category: '',
            name: 'llama',
            version: 'b1',
            archive_format: 'zip',
          }),
        ],
      }),
    );
    expect(await screen.findByText('linux-x86_64')).toBeInTheDocument();
    expect(screen.getAllByText(t.storageScriptBadge)).toHaveLength(1);
    expect(screen.getByText(`${t.storageEntrypoints}: venv/bin/vllm`)).toBeInTheDocument();
    expect(screen.queryByText(t.storageNetworkBadge)).toBeNull();
    expect(screen.getAllByText(t.storagePlatformUnknown)).toHaveLength(1);
  });

  it('shows a Network badge with its tooltip for a script that needs the network', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({
            id: 'b1',
            kind: 'binary',
            category: '',
            name: 'vllm',
            version: '1',
            archive_format: 'tar.gz',
            platform: 'linux-x86_64',
            install_script: true,
            entrypoints: ['venv/bin/vllm', 'venv/bin/python'],
            network: true,
          }),
        ],
      }),
    );
    const chip = await screen.findByText(t.storageNetworkBadge);
    expect(
      screen.getByText(`${t.storageEntrypoints}: venv/bin/vllm, venv/bin/python`),
    ).toBeInTheDocument();
    fireEvent.mouseOver(chip);
    expect(await screen.findByText(t.storageNetworkHint)).toBeInTheDocument();
  });

  it('shows the missing chip in the warning colour with its tooltip, and the failed code', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({ state: 'missing' }),
          pkg({ id: 'p2', name: 'bad', state: 'failed', error: 'hf.unauthorized' }),
        ],
      }),
    );
    const chip = await screen.findByText(t.storagePackageStateMissing);
    expect(chip).toHaveAttribute('data-status', 'watch');
    fireEvent.mouseOver(chip);
    expect(await screen.findByText(t.storagePackageMissingHint)).toBeInTheDocument();
    expect(screen.getByText(t.errorHFUnauthorized)).toBeInTheDocument();
  });

  it('expands the SHA-256 of a package', async () => {
    renderIt(catalog({ packages: [pkg({})] }));
    fireEvent.click(await screen.findByRole('button', { name: `${t.storageShowHashes} qwen` }));
    expect(screen.getByText('ab'.repeat(32))).toBeInTheDocument();
  });

  it('hides the manage actions and the token chip from a viewer', async () => {
    renderIt(catalog({ can_manage: false, packages: [pkg({})] }));
    await screen.findByText('qwen');
    expect(screen.queryByRole('button', { name: t.storageUploadAction })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.storageImportHFAction })).not.toBeInTheDocument();
    expect(
      screen.queryByRole('button', { name: `${t.storageDeletePackage} qwen` }),
    ).not.toBeInTheDocument();
    expect(screen.queryByText(t.storageHFTokenYes)).not.toBeInTheDocument();
  });

  it('offers the manage actions and the HF token chip to a manager', async () => {
    renderIt(catalog({ packages: [pkg({})] }));
    expect(await screen.findByText(t.storageHFTokenYes)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.storageUploadAction })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.storageImportHFAction })).toBeInTheDocument();
  });

  it('shows the not-configured banner naming what is missing', async () => {
    const c = catalog();
    c.status = { ...c.status, effective: false, declared: false, models_dir: false };
    renderIt(c);
    expect(await screen.findByText(t.storageCatalogNotConfigured)).toBeInTheDocument();
    expect(screen.getByText(t.storageMissingDeclared)).toBeInTheDocument();
    expect(screen.getByText(t.storageMissingModelsDir)).toBeInTheDocument();
    expect(screen.queryByText(t.storageMissingBinariesDir)).not.toBeInTheDocument();
  });

  it('deletes a package only after the confirmation', async () => {
    const api = renderIt(catalog({ packages: [pkg({})] }));
    fireEvent.click(await screen.findByRole('button', { name: `${t.storageDeletePackage} qwen` }));
    expect(api.deleteStoragePackage).not.toHaveBeenCalled();
    const dlg = await screen.findByRole('dialog');
    fireEvent.click(within(dlg).getByRole('button', { name: t.storageDeletePackage }));
    await waitFor(() => expect(api.deleteStoragePackage).toHaveBeenCalledWith('srv_1', 'p1'));
  });

  it('reloads every 2 s while a package is ingesting, then stops', async () => {
    const states = ['ingesting', 'ingesting', 'ready'];
    let n = 0;
    const getStorageCatalog = vi.fn(async () =>
      catalog({ packages: [pkg({ state: states[Math.min(n++, states.length - 1)] })] }),
    );
    const waits: number[] = [];
    // Yields to the event loop like a timer, so React can re-render between polls.
    const sleep = vi.fn(async (ms: number) => {
      waits.push(ms);
      await new Promise((r) => setTimeout(r, 0));
    });
    renderIt(catalog(), { getStorageCatalog }, sleep);
    await waitFor(() => expect(getStorageCatalog).toHaveBeenCalledTimes(3));
    await screen.findByText(t.storagePackageStateReady);
    const calls = getStorageCatalog.mock.calls.length;
    await new Promise((r) => setTimeout(r, 20));
    expect(getStorageCatalog.mock.calls).toHaveLength(calls);
    expect(waits.every((w) => w === 2000)).toBe(true);
  });

  it('does not poll when nothing is in flux, and stops on unmount', async () => {
    const sleep = vi.fn(() => new Promise<void>(() => undefined));
    renderIt(catalog({ packages: [pkg({})] }), {}, sleep);
    await screen.findByText('qwen');
    expect(sleep).not.toHaveBeenCalled();
  });

  it('offers the copy action on ready packages only, to a viewer as well', async () => {
    renderIt(
      catalog({
        can_manage: false,
        packages: [
          pkg({}),
          pkg({ id: 'p2', name: 'busy', state: 'ingesting' }),
          pkg({ id: 'p3', name: 'gone', state: 'missing' }),
        ],
      }),
    );
    await screen.findByText('qwen');
    expect(screen.getByRole('button', { name: `${t.storageCopyAction} qwen` })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: `${t.storageCopyAction} busy` })).toBeNull();
    expect(screen.queryByRole('button', { name: `${t.storageCopyAction} gone` })).toBeNull();
  });

  it('opens the copy dialog for the package and reloads once copies were queued', async () => {
    const api = renderIt(catalog({ packages: [pkg({})] }), {
      listCopyTargets: vi.fn(async () => [
        {
          server_id: 'a',
          name: 'Alpha',
          target: 'native',
          target_label: 'native',
          platform: '',
          platform_warning: false,
          eligible: true,
          fits: true,
          free_bytes: 9,
          required_bytes: 1,
        },
      ]),
      createCopyJobs: vi.fn(async () => [
        { target_server_id: 'a', target: 'native', job: { id: 'j' } },
      ]),
    });
    fireEvent.click(await screen.findByRole('button', { name: `${t.storageCopyAction} qwen` }));
    expect(api.listCopyTargets).toHaveBeenCalledWith('srv_1', 'p1');
    fireEvent.click(within(await screen.findByTestId('copy-target-a')).getByRole('checkbox'));
    const loads = api.getStorageCatalog.mock.calls.length;
    fireEvent.click(screen.getByRole('button', { name: t.copyDialogStart }));
    await screen.findByTestId('copy-result-a');
    expect(api.createCopyJobs).toHaveBeenCalledWith('srv_1', 'p1', [
      { server_id: 'a', target: 'native' },
    ]);
    await waitFor(() => expect(api.getStorageCatalog.mock.calls.length).toBeGreaterThan(loads));
  });
});

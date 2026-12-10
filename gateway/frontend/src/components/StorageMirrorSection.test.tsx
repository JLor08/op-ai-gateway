// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { StorageMirrorSection } from './StorageMirrorSection';
import { messages } from '../i18n';
import { formatBytes } from './shared/formatBytes';
import type { MirrorProfile, MirrorSource, StorageMirror } from '../api';

const t = messages.de;
afterEach(cleanup);

const server = { id: 'st1', name: 'Store A' };

function mirror(over: Partial<StorageMirror> = {}): StorageMirror {
  return {
    server_id: 'st1',
    internet: true,
    effective_internet: true,
    retention: 'lru',
    max_bytes: 10 * 1024 ** 3,
    sources: [
      {
        source_id: 's1',
        name: 'pypi',
        type: 'pypi',
        priority: 1,
        credential_env: 'OP_MIRROR_CRED_PYPI',
      },
    ],
    agent: {
      declared: true,
      reported: true,
      local_internet: true,
      local_max_bytes: 0,
      tools: { uv: true },
      listening: true,
      used_bytes: 2560,
      space_exhausted: false,
      usage: [
        { source: 'pypi', entries: 42, bytes: 2048, prefill_bytes: 1024 },
        { source: 'old', entries: 3, bytes: 512, prefill_bytes: 0 },
      ],
    },
    peer_key_created_at: '2026-12-01T00:00:00Z',
    can_manage: false,
    ...over,
  };
}

const profiles: MirrorProfile[] = [
  {
    id: 'p1',
    name: 'cuda',
    target: {},
    sources: [{ source_id: 's1', name: 'pypi', type: 'pypi', primary: true }],
    prefill: [{ type: 'pypi', spec: 'torch' }],
    assigned_servers: [],
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
  },
  {
    id: 'p2',
    name: 'other',
    target: {},
    sources: [{ source_id: 's9', name: 'elsewhere', type: 'pypi', primary: true }],
    prefill: [{ type: 'pypi', spec: 'numpy' }],
    assigned_servers: [],
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
  },
];

const allSources: MirrorSource[] = [
  {
    id: 's2',
    name: 'pytorch-cpu',
    type: 'pypi',
    config: {},
    redirect_hosts: [],
    variant_group: 'pytorch',
    sync: false,
    served_by: [],
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
  },
];

function renderIt(m: StorageMirror, isSystemAdmin = false, extra: Record<string, unknown> = {}) {
  const api = {
    getStorageMirror: vi.fn(async () => m),
    putStorageMirror: vi.fn(async () => m),
    deleteStorageMirrorCache: vi.fn(async () => ({
      id: 'd1',
      server_id: 'st1',
      source: 'pypi',
      prefix: 'simple/torch',
      state: 'queued',
      entries: 0,
      bytes: 0,
      created_at: '2026-12-10T00:00:00Z',
      finished_at: null,
    })),
    listMirrorSources: vi.fn(async () => allSources),
    listMirrorProfiles: vi.fn(async () => profiles),
    listMirrorPrefillRuns: vi.fn(async () => []),
    startMirrorPrefill: vi.fn(),
    ...extra,
  };
  render(
    <StorageMirrorSection t={t} api={api as never} server={server} isSystemAdmin={isSystemAdmin} />,
  );
  return api;
}

describe('StorageMirrorSection', () => {
  it('shows a viewer the sources and usage only', async () => {
    const api = renderIt(mirror());
    const table = await screen.findByRole('table', { name: t.mirrorStorageServedSources });
    const row = within(table).getByRole('row', { name: /OP_MIRROR_CRED_PYPI/ });
    expect(within(row).getByText('42')).toBeInTheDocument();
    expect(within(row).getByText('2.00 KiB')).toBeInTheDocument();
    expect(within(row).getByText('1.00 KiB')).toBeInTheDocument();
    // A cache the server no longer serves still shows.
    expect(within(table).getByText(t.mirrorStorageNotServed)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.mirrorCacheDelete('pypi') })).toBeNull();
    // The cache browser is there for a viewer, without delete controls.
    expect(screen.getByRole('button', { name: t.mirrorCacheShow })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.mirrorCacheDeleteFilter })).toBeNull();
    expect(screen.queryByRole('button', { name: t.mirrorStorageEdit })).toBeNull();
    expect(screen.queryByRole('button', { name: t.mirrorPrefillRun })).toBeNull();
    expect(api.listMirrorProfiles).not.toHaveBeenCalled();
    expect(api.listMirrorSources).not.toHaveBeenCalled();
  });

  it('shows an error when the source or profile list fails to load', async () => {
    renderIt(mirror({ can_manage: true }), true, {
      listMirrorSources: vi.fn(async () => {
        throw new Error('sources down');
      }),
    });
    expect(await screen.findByText(/sources down/)).toHaveTextContent(
      t.mirrorListLoadFailed('').trim(),
    );
  });

  it('reports an entry deleted from the cache browser in the last-delete status', async () => {
    const entry = {
      key: 'simple/torch/a.whl',
      size: 10,
      kind: 'artifact',
      origin: 'on_demand',
      fetched_at: '2026-12-01T10:00:00Z',
      last_access: '2026-12-02T10:00:00Z',
      unverified: false,
    };
    const api = renderIt(mirror({ can_manage: true }), false, {
      requestMirrorCacheListing: vi.fn(async () => ({
        id: 'l1',
        state: 'ready',
        source: 'pypi',
        prefix: '',
        after: '',
        next: '',
        matched: 1,
        error_code: '',
        entries: [entry],
      })),
      getMirrorCacheListing: vi.fn(),
      deleteStorageMirrorCache: vi.fn(async () => ({
        id: 'd2',
        server_id: 'st1',
        source: 'pypi',
        prefix: 'simple/torch/a.whl',
        exact: true,
        state: 'queued',
        entries: 0,
        bytes: 0,
        created_at: '2026-12-10T00:00:00Z',
        finished_at: null,
      })),
    });
    fireEvent.click(await screen.findByRole('button', { name: t.mirrorCacheShow }));
    fireEvent.click(
      await screen.findByRole('button', { name: t.mirrorCacheDeleteRow('simple/torch/a.whl') }),
    );
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.mirrorDelete }),
    );
    await waitFor(() =>
      expect(api.deleteStorageMirrorCache).toHaveBeenCalledWith(
        'st1',
        'pypi',
        'simple/torch/a.whl',
        true,
      ),
    );
    // An exact delete names the one key, not a prefix.
    expect(await screen.findByTestId('storage-mirror-last-delete')).toHaveTextContent(
      t.mirrorCacheDeleteEntryStatus('simple/torch/a.whl', 'pypi', t.mirrorStateQueued),
    );
  });

  it('lets a manager delete a cache prefix, and run the prefill of a profile with a served source', async () => {
    const api = renderIt(mirror({ can_manage: true }));
    fireEvent.click(await screen.findByRole('button', { name: t.mirrorCacheDelete('pypi') }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText(t.mirrorCacheDeletePrefix), {
      target: { value: ' simple/torch ' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorDelete }));
    await waitFor(() =>
      expect(api.deleteStorageMirrorCache).toHaveBeenCalledWith('st1', 'pypi', 'simple/torch'),
    );
    expect(await screen.findByTestId('storage-mirror-last-delete')).toHaveTextContent(
      t.mirrorCacheDeleteStatus('pypi', 'simple/torch', t.mirrorStateQueued),
    );
    // A leftover cache is deletable too.
    expect(
      await screen.findByRole('button', { name: t.mirrorCacheDelete('old') }),
    ).toBeInTheDocument();
    // Only the profile that includes a source this server serves.
    expect(
      await screen.findByRole('region', { name: t.mirrorPrefillPanelTitle('cuda') }),
    ).toBeInTheDocument();
    expect(screen.queryByRole('region', { name: t.mirrorPrefillPanelTitle('other') })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: t.mirrorPrefillRun }));
    await waitFor(() => expect(api.startMirrorPrefill).toHaveBeenCalledWith('p1'));
    expect(screen.queryByRole('button', { name: t.mirrorStorageEdit })).toBeNull();
  });

  it('gives an admin the edit controls and puts the settings', async () => {
    const api = renderIt(mirror({ can_manage: true }), true);
    fireEvent.click(await screen.findByRole('button', { name: t.mirrorStorageEdit }));
    const editor = screen.getByTestId('storage-mirror-editor');
    fireEvent.click(within(editor).getByRole('checkbox', { name: t.mirrorStorageInternet }));
    fireEvent.change(within(editor).getByLabelText(t.mirrorStorageLimitGiB), {
      target: { value: '2' },
    });
    fireEvent.change(within(editor).getByLabelText(t.mirrorColPriority), {
      target: { value: '3' },
    });
    await waitFor(() => expect(api.listMirrorSources).toHaveBeenCalled());
    fireEvent.mouseDown(within(editor).getByRole('combobox', { name: t.mirrorStorageAddSource }));
    fireEvent.click(screen.getByRole('option', { name: 'pytorch-cpu (pypi)' }));
    fireEvent.click(within(editor).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.putStorageMirror).toHaveBeenCalledTimes(1));
    expect(api.putStorageMirror).toHaveBeenCalledWith('st1', {
      internet: false,
      retention: 'lru',
      max_bytes: 2 * 1024 ** 3,
      sources: [
        { source_id: 's1', priority: 3, credential_env: 'OP_MIRROR_CRED_PYPI' },
        { source_id: 's2', priority: 0, credential_env: '' },
      ],
    });
  });

  it('sends the stored byte limit back unchanged unless the GiB field is edited', async () => {
    const odd = 1234567891; // not a whole number of GiB at 3 decimals
    const api = renderIt(mirror({ can_manage: true, max_bytes: odd }), true);
    fireEvent.click(await screen.findByRole('button', { name: t.mirrorStorageEdit }));
    const editor = screen.getByTestId('storage-mirror-editor');
    expect(within(editor).getByLabelText(t.mirrorStorageLimitGiB)).toHaveValue(1.15);
    fireEvent.change(within(editor).getByLabelText(t.mirrorColPriority), {
      target: { value: '4' },
    });
    fireEvent.click(within(editor).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.putStorageMirror).toHaveBeenCalledTimes(1));
    expect(api.putStorageMirror).toHaveBeenCalledWith(
      'st1',
      expect.objectContaining({ max_bytes: odd }),
    );
  });

  it('says "local switch off" when the agent reports internet off', async () => {
    renderIt(
      mirror({
        effective_internet: false,
        agent: { ...mirror().agent, local_internet: false },
      }),
    );
    expect(await screen.findByText(t.mirrorStorageLocalSwitchOff)).toBeInTheDocument();
  });

  it('does not say "local switch off" while the local switch is on', async () => {
    renderIt(mirror());
    await screen.findByTestId('storage-mirror-settings');
    expect(screen.queryByText(t.mirrorStorageLocalSwitchOff)).toBeNull();
  });

  it('shows the total used against the effective cap', async () => {
    // The local cap (4 KiB) is smaller than the portal's (10 GiB).
    renderIt(mirror({ agent: { ...mirror().agent, local_max_bytes: 4096 } }));
    expect(await screen.findByTestId('storage-mirror-used')).toHaveTextContent(
      t.mirrorStorageUsedOf(formatBytes(2560), formatBytes(4096)),
    );
    expect(screen.queryByTestId('storage-mirror-full')).toBeNull();
  });

  it('warns that a keep store is full when the agent reports it', async () => {
    renderIt(mirror({ retention: 'keep', agent: { ...mirror().agent, space_exhausted: true } }));
    expect(await screen.findByTestId('storage-mirror-full')).toHaveTextContent(t.mirrorStorageFull);
  });

  it('warns that a keep store is full when the total reaches the cap', async () => {
    renderIt(mirror({ retention: 'keep', max_bytes: 2560 }));
    expect(await screen.findByTestId('storage-mirror-full')).toBeInTheDocument();
  });

  it('compares the cap with the agent total, not the per-source sum', async () => {
    // A 1 KiB blob shared by both sources: the rows sum to 2.5 KiB, the
    // store holds 1.5 KiB, under the 2 KiB cap.
    renderIt(
      mirror({
        retention: 'keep',
        max_bytes: 2048,
        agent: { ...mirror().agent, used_bytes: 1536 },
      }),
    );
    expect(await screen.findByTestId('storage-mirror-used')).toHaveTextContent(
      t.mirrorStorageUsedOf(formatBytes(1536), formatBytes(2048)),
    );
    expect(screen.queryByTestId('storage-mirror-full')).toBeNull();
  });

  it('does not warn under lru, which evicts', async () => {
    renderIt(mirror({ max_bytes: 2560 }));
    await screen.findByTestId('storage-mirror-used');
    expect(screen.queryByTestId('storage-mirror-full')).toBeNull();
  });
});

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MirrorCacheBrowser } from './MirrorCacheBrowser';
import { messages } from '../../i18n';
import { PortalApiError, type MirrorCacheEntry, type MirrorCacheListing } from '../../api';

const t = messages.en;

beforeEach(() => {
  vi.useFakeTimers();
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

function entry(key: string, over: Partial<MirrorCacheEntry> = {}): MirrorCacheEntry {
  return {
    key,
    size: 2048,
    kind: 'artifact',
    origin: 'on_demand',
    fetched_at: '2026-12-01T10:00:00Z',
    last_access: '2026-12-02T10:00:00Z',
    unverified: false,
    ...over,
  };
}

function listing(over: Partial<MirrorCacheListing> = {}): MirrorCacheListing {
  return {
    id: 'l1',
    state: 'ready',
    source: 'pypi',
    prefix: '',
    after: '',
    next: '',
    matched: 0,
    error_code: '',
    entries: [],
    ...over,
  };
}

function makeApi(over: Record<string, unknown> = {}) {
  return {
    requestMirrorCacheListing: vi.fn(async () => listing({ state: 'pending' })),
    getMirrorCacheListing: vi.fn(async () =>
      listing({
        matched: 2,
        entries: [entry('simple/torch/a.whl'), entry('simple/torch/b.whl', { unverified: true })],
      }),
    ),
    deleteStorageMirrorCache: vi.fn(async () => ({})),
    ...over,
  };
}

function renderIt(api: ReturnType<typeof makeApi>, canManage = false) {
  render(
    <MirrorCacheBrowser
      t={t}
      api={api as never}
      serverId="st1"
      sources={['pypi', 'old']}
      canManage={canManage}
    />,
  );
}

async function tick(ms = 1000) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

async function show() {
  fireEvent.click(screen.getByRole('button', { name: t.mirrorCacheShow }));
  await tick(0);
}

describe('MirrorCacheBrowser', () => {
  it('lists entries after polling', async () => {
    const api = makeApi();
    renderIt(api);
    await show();
    expect(screen.queryByText('simple/torch/a.whl')).toBeNull();
    await tick();
    expect(screen.getByText('simple/torch/a.whl')).toBeInTheDocument();
    expect(screen.getByText('simple/torch/b.whl')).toBeInTheDocument();
    expect(screen.getAllByText(t.mirrorCacheUnverified)).toHaveLength(1);
    expect(screen.getByText(t.mirrorCacheMatched(2))).toBeInTheDocument();
    expect(api.requestMirrorCacheListing).toHaveBeenCalledWith('st1', {
      source: 'pypi',
      prefix: '',
      after: '',
    });
    expect(api.getMirrorCacheListing).toHaveBeenCalledWith('st1', 'l1');
  });

  it('pages forward and back', async () => {
    const api = makeApi({
      requestMirrorCacheListing: vi.fn(async () =>
        listing({ entries: [entry('a/1')], next: 'a/2', matched: 3 }),
      ),
    });
    renderIt(api);
    await show();
    fireEvent.click(screen.getByRole('button', { name: t.mirrorCacheNext }));
    await tick(0);
    expect(api.requestMirrorCacheListing).toHaveBeenLastCalledWith(
      'st1',
      expect.objectContaining({ after: 'a/2' }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.mirrorCacheBack }));
    await tick(0);
    expect(api.requestMirrorCacheListing).toHaveBeenLastCalledWith(
      'st1',
      expect.objectContaining({ after: '' }),
    );
  });

  it('shows a viewer no delete buttons', async () => {
    renderIt(makeApi());
    await show();
    await tick();
    expect(screen.queryByRole('button', { name: /^Delete/ })).toBeNull();
  });

  it('deletes a row exactly by its key after a confirm', async () => {
    const api = makeApi();
    renderIt(api, true);
    await show();
    await tick();
    fireEvent.click(
      screen.getByRole('button', { name: t.mirrorCacheDeleteRow('simple/torch/a.whl') }),
    );
    expect(
      screen.getByText(t.mirrorCacheDeleteConfirmRow('simple/torch/a.whl')),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.mirrorDelete }));
    await tick(0);
    expect(api.deleteStorageMirrorCache).toHaveBeenCalledWith(
      'st1',
      'pypi',
      'simple/torch/a.whl',
      true,
    );
    // The delete refreshes the listing.
    expect(api.requestMirrorCacheListing).toHaveBeenCalledTimes(2);
  });

  it('deletes the filter prefix with prefix semantics', async () => {
    const api = makeApi();
    renderIt(api, true);
    fireEvent.change(screen.getByLabelText(t.mirrorCachePrefix), {
      target: { value: 'simple/torch/' },
    });
    await show();
    await tick();
    fireEvent.click(screen.getByRole('button', { name: t.mirrorCacheDeleteFilter }));
    expect(screen.getByText(t.mirrorCacheDeleteConfirm('simple/torch/'))).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.mirrorDelete }));
    await tick(0);
    expect(api.deleteStorageMirrorCache).toHaveBeenCalledWith(
      'st1',
      'pypi',
      'simple/torch/',
      false,
    );
  });

  it('shows unsupported', async () => {
    const api = makeApi({
      requestMirrorCacheListing: vi.fn(async () => {
        throw new PortalApiError(409, 'mirror.cache_list_unsupported', 'x');
      }),
    });
    renderIt(api);
    await show();
    expect(screen.getByText(t.mirrorCacheUnsupported)).toBeInTheDocument();
  });

  it('shows busy on the pending bound', async () => {
    const api = makeApi({
      requestMirrorCacheListing: vi.fn(async () => {
        throw new PortalApiError(429, 'mirror.cache_list_limit', 'x');
      }),
    });
    renderIt(api);
    await show();
    expect(screen.getByText(t.mirrorCacheBusy)).toBeInTheDocument();
  });

  it('shows the code of a failed listing', async () => {
    const api = makeApi({
      getMirrorCacheListing: vi.fn(async () =>
        listing({ state: 'failed', error_code: 'mirror.cache_list_failed' }),
      ),
    });
    renderIt(api);
    await show();
    await tick();
    expect(screen.getByText(/mirror\.cache_list_failed/)).toBeInTheDocument();
  });

  it('stops polling after 30 tries', async () => {
    const api = makeApi({
      getMirrorCacheListing: vi.fn(async () => listing({ state: 'pending' })),
    });
    renderIt(api);
    await show();
    for (let i = 0; i < 35; i++) await tick();
    expect(api.getMirrorCacheListing).toHaveBeenCalledTimes(30);
    expect(screen.getByText(t.mirrorCacheTimeout)).toBeInTheDocument();
  });

  it('stops polling when unmounted', async () => {
    const api = makeApi({
      getMirrorCacheListing: vi.fn(async () => listing({ state: 'pending' })),
    });
    renderIt(api);
    await show();
    await tick();
    cleanup();
    const calls = api.getMirrorCacheListing.mock.calls.length;
    await tick(5000);
    expect(api.getMirrorCacheListing.mock.calls.length).toBe(calls);
  });
});

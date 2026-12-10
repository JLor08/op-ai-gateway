// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { createPortalApi, PortalApiError } from '../api';

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const sourceBody = {
  name: 'pypi',
  type: 'pypi',
  config: { url: 'https://pypi.org/simple' },
  redirect_hosts: ['files.pythonhosted.org'],
  variant_group: '',
  sync: false,
};
const profileBody = {
  name: 'p',
  target: { platform: 'linux-x86_64' },
  sources: [{ source_id: 's1', primary: true }],
  prefill: [{ type: 'pypi', spec: 'torch' }],
};

describe('mirror cache routes', () => {
  it('lists through the listing routes and sends exact only when set', async () => {
    const fetcher = vi.fn(async (_url: string, _init: { method?: string; body?: unknown }) =>
      json({}),
    );
    const api = createPortalApi(fetcher as never);
    await api.requestMirrorCacheListing('st 1', { source: 'pypi', prefix: 'a', after: '' });
    await api.getMirrorCacheListing('st 1', 'l/1');
    await api.deleteStorageMirrorCache('st 1', 'pypi', 'a');
    await api.deleteStorageMirrorCache('st 1', 'pypi', 'a/b', true);
    const calls = fetcher.mock.calls.map((c) => [c[1]?.method ?? 'GET', c[0], c[1]?.body]);
    const base = '/api/portal/storage-servers/st%201/mirror';
    expect(calls.map((c) => c.slice(0, 2))).toEqual([
      ['POST', `${base}/cache-listings`],
      ['GET', `${base}/cache-listings/l%2F1`],
      ['POST', `${base}/cache-deletes`],
      ['POST', `${base}/cache-deletes`],
    ]);
    expect(JSON.parse(String(calls[2][2]))).toEqual({ source: 'pypi', prefix: 'a' });
    expect(JSON.parse(String(calls[3][2]))).toEqual({ source: 'pypi', prefix: 'a/b', exact: true });
  });
});

describe('mirror routes', () => {
  it('hits the documented path and method for every call', async () => {
    const fetcher = vi.fn().mockImplementation(async (_url: string, init: RequestInit) => {
      if (init.method === 'DELETE' || String(_url).endsWith('/rotate-key')) {
        return new Response(null, { status: 204 });
      }
      return json({ data: [] });
    });
    const api = createPortalApi(fetcher);
    await api.listMirrorTypes();
    await api.listMirrorSources();
    await api.createMirrorSource(sourceBody);
    await api.updateMirrorSource('s/1', sourceBody);
    await api.deleteMirrorSource('s 1');
    await api.listMirrorProfiles();
    await api.createMirrorProfile(profileBody);
    await api.updateMirrorProfile('p1', profileBody);
    await api.deleteMirrorProfile('p1');
    await api.listMirrorPrefillRuns('p1');
    await api.startMirrorPrefill('p1');
    await api.getStorageMirror('st 1');
    await api.putStorageMirror('st1', {
      internet: true,
      retention: 'lru',
      max_bytes: 5,
      sources: [{ source_id: 's1', priority: 0, credential_env: '' }],
    });
    await api.deleteStorageMirrorCache('st1', 'pypi', 'simple/torch');
    await api.getServerMirror('ai 1');
    await api.putServerMirror('ai1', { profile_id: 'p1', container_access: true });
    await api.rotateServerMirrorKey('ai1');
    const calls = fetcher.mock.calls.map((c) => [c[1]?.method ?? 'GET', c[0]]);
    expect(calls).toEqual([
      ['GET', '/api/portal/mirror/types'],
      ['GET', '/api/portal/mirror/sources'],
      ['POST', '/api/portal/mirror/sources'],
      ['PUT', '/api/portal/mirror/sources/s%2F1'],
      ['DELETE', '/api/portal/mirror/sources/s%201'],
      ['GET', '/api/portal/mirror/profiles'],
      ['POST', '/api/portal/mirror/profiles'],
      ['PUT', '/api/portal/mirror/profiles/p1'],
      ['DELETE', '/api/portal/mirror/profiles/p1'],
      ['GET', '/api/portal/mirror/profiles/p1/prefill-runs'],
      ['POST', '/api/portal/mirror/profiles/p1/prefill-runs'],
      ['GET', '/api/portal/storage-servers/st%201/mirror'],
      ['PUT', '/api/portal/storage-servers/st1/mirror'],
      ['POST', '/api/portal/storage-servers/st1/mirror/cache-deletes'],
      ['GET', '/api/portal/servers/ai%201/mirror'],
      ['PUT', '/api/portal/servers/ai1/mirror'],
      ['POST', '/api/portal/servers/ai1/mirror/rotate-key'],
    ]);
    const bodyOf = (i: number) => JSON.parse(fetcher.mock.calls[i][1].body as string);
    expect(bodyOf(2)).toEqual(sourceBody);
    expect(bodyOf(6)).toEqual(profileBody);
    expect(bodyOf(13)).toEqual({ source: 'pypi', prefix: 'simple/torch' });
    expect(bodyOf(15)).toEqual({ profile_id: 'p1', container_access: true });
    // Every mutating call carries the CSRF header.
    for (const [, init] of fetcher.mock.calls) {
      if (init.method && init.method !== 'GET') {
        expect(init.headers['X-OP-CSRF']).toBe('1');
      }
    }
  });

  it('unwraps data for every list', async () => {
    const fetcher = vi.fn().mockImplementation(async () => json({ data: [{ id: 'x' }] }));
    const api = createPortalApi(fetcher);
    expect(await api.listMirrorTypes()).toEqual([{ id: 'x' }]);
    expect(await api.listMirrorSources()).toEqual([{ id: 'x' }]);
    expect(await api.listMirrorProfiles()).toEqual([{ id: 'x' }]);
    expect(await api.listMirrorPrefillRuns('p1')).toEqual([{ id: 'x' }]);
  });

  it('throws the API error code', async () => {
    const fetcher = vi
      .fn()
      .mockResolvedValue(
        json({ error: { code: 'mirror.name_taken', message: 'taken', type: 'x' } }, 409),
      );
    const err = await createPortalApi(fetcher)
      .createMirrorSource(sourceBody)
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(PortalApiError);
    expect((err as PortalApiError).code).toBe('mirror.name_taken');
  });
});

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { createPortalApi, PortalApiError } from '../api';

function json(body: unknown, status = 200, headers: Record<string, string> = {}) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json', ...headers },
  });
}

describe('storage routes', () => {
  it('uses the documented paths and methods', async () => {
    const fetcher = vi.fn().mockImplementation(async () => json({ data: [] }));
    const api = createPortalApi(fetcher);
    await api.getStorageCatalog('s/1');
    await api.deleteStoragePackage('s1', 'p 1');
    await api.createStorageUpload('s1', {
      kind: 'model',
      category: 'chat',
      name: 'm',
      version: '',
      archive_format: '',
      files: [],
    });
    await api.getStorageUploadStatus('s1', 'j1');
    await api.requestHFListing('s1', { repo: 'a/b', revision: 'main' });
    await api.getHFListing('s1', 'r1');
    await api.createHFImport('s1', { request_id: 'r1', category: 'chat', name: 'm', paths: ['a'] });
    expect(await api.listStorageJobs('s1', { active: true, limit: 5 })).toEqual([]);
    await api.listStorageJobs('s1');
    const calls = fetcher.mock.calls.map((c) => [c[1].method ?? 'GET', c[0]]);
    expect(calls).toEqual([
      ['GET', '/api/portal/storage-servers/s%2F1/packages'],
      ['DELETE', '/api/portal/storage-servers/s1/packages/p%201'],
      ['POST', '/api/portal/storage-servers/s1/uploads'],
      ['GET', '/api/portal/storage-servers/s1/uploads/j1'],
      ['POST', '/api/portal/storage-servers/s1/hf/listings'],
      ['GET', '/api/portal/storage-servers/s1/hf/listings/r1'],
      ['POST', '/api/portal/storage-servers/s1/hf/imports'],
      ['GET', '/api/portal/storage-servers/s1/jobs?active=1&limit=5'],
      ['GET', '/api/portal/storage-servers/s1/jobs'],
    ]);
  });

  it('posts the copy targets, never the legacy target_server_ids', async () => {
    const fetcher = vi.fn().mockResolvedValue(json({ data: [] }));
    await createPortalApi(fetcher).createCopyJobs('s1', 'p1', [
      { server_id: 'a', target: 'native' },
      { server_id: 'a', target: 'wsl:Ubuntu-24.04' },
    ]);
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/storage-servers/s1/packages/p1/copies');
    expect(init.method).toBe('POST');
    expect(JSON.parse(init.body)).toEqual({
      targets: [
        { server_id: 'a', target: 'native' },
        { server_id: 'a', target: 'wsl:Ubuntu-24.04' },
      ],
    });
  });

  it('cancels a job with POST and reads the 204', async () => {
    const fetcher = vi.fn().mockResolvedValue(new Response(null, { status: 204 }));
    await createPortalApi(fetcher).cancelStorageJob('j/1');
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/storage-jobs/j%2F1/cancel');
    expect(init.method).toBe('POST');
    expect(init.headers['X-OP-CSRF']).toBe('1');
  });

  it('PUTs a chunk as a raw body with the CSRF header', async () => {
    const fetcher = vi.fn().mockResolvedValue(json({ received_bytes: 3, complete: false }));
    const chunk = new Blob([new Uint8Array([1, 2, 3])]);
    const res = await createPortalApi(fetcher).putStorageUploadChunk('s1', 'j1', 2, 10, chunk);
    expect(res).toEqual({ received_bytes: 3, complete: false });
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/storage-servers/s1/uploads/j1/files/2?offset=10');
    expect(init.method).toBe('PUT');
    expect(init.headers['X-OP-CSRF']).toBe('1');
    expect(init.body.size).toBe(3);
    expect(init.credentials).toBe('include');
  });

  it('keeps the relayed fields and Retry-After on a chunk error', async () => {
    const fetcher = vi.fn().mockResolvedValue(
      json(
        {
          error: { code: 'upload.offset_mismatch', message: 'x' },
          received_bytes: 4096,
          error_code: 'e1',
        },
        409,
        { 'Retry-After': '2' },
      ),
    );
    const err = await createPortalApi(fetcher)
      .putStorageUploadChunk('s1', 'j1', 0, 0, new Blob(['a']))
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(PortalApiError);
    const e = err as PortalApiError;
    expect([e.status, e.code, e.receivedBytes, e.errorCode, e.retryAfterSeconds]).toEqual([
      409,
      'upload.offset_mismatch',
      4096,
      'e1',
      2,
    ]);
  });
});

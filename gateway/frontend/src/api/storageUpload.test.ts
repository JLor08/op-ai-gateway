// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { PortalApiError } from '../api';
import { uploadStorageFiles } from './storageUpload';
import type { StorageUpload } from './storage';

function json(body: unknown, status = 200, headers: Record<string, string> = {}) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json', ...headers },
  });
}
const err = (status: number, code: string, extra: Record<string, unknown> = {}, h = {}) =>
  json({ error: { code, message: code }, ...extra }, status, h);

function upload(sizes: number[], chunk = 4): StorageUpload {
  return {
    job_id: 'j1',
    package_id: 'p1',
    chunk_bytes: chunk,
    files: sizes.map((s, i) => ({ rel_path: `f${i}`, size: s, expected_sha256: '' })),
  };
}
const file = (n: number, name = 'f') => new File([new Uint8Array(n).fill(7)], name);
const status = (recv: number[], sizes: number[]) => ({
  state: 'receiving',
  files: recv.map((r, i) => ({
    rel_path: `f${i}`,
    received_bytes: r,
    complete: r >= sizes[i] && sizes[i] > 0,
  })),
});

type Put = { index: number; offset: number; size: number };
// A fake gateway: GET status, PUT chunk; `script` can answer a PUT instead.
function fake(
  sizes: number[],
  start: number[],
  script: (n: number, put: Put) => Response | undefined = () => undefined,
) {
  const held = [...start];
  const puts: Put[] = [];
  let n = 0;
  const fetcher = vi.fn(async (url: string | URL | Request, init?: RequestInit) => {
    const u = String(url);
    if (!init?.method || init.method === 'GET') return json(status(held, sizes));
    const m = /files\/(\d+)\?offset=(\d+)/.exec(u)!;
    const put = { index: Number(m[1]), offset: Number(m[2]), size: (init.body as Blob).size };
    puts.push(put);
    const scripted = script(n++, put);
    if (scripted) return scripted;
    held[put.index] = put.offset + put.size;
    return json({ received_bytes: held[put.index], complete: held[put.index] >= sizes[put.index] });
  });
  return { fetcher: fetcher as unknown as typeof fetch, puts, held, fetchMock: fetcher };
}

function readBlob(b: Blob): Promise<ArrayBuffer> {
  return new Promise((resolve, reject) => {
    const r = new FileReader();
    r.onload = () => resolve(r.result as ArrayBuffer);
    r.onerror = () => reject(r.error);
    r.readAsArrayBuffer(b);
  });
}

describe('uploadStorageFiles', () => {
  const sleeps: number[] = [];
  const sleep = async (ms: number) => {
    sleeps.push(ms);
  };
  const run = (
    f: ReturnType<typeof fake>,
    sizes: number[],
    files = sizes.map((s) => file(s)),
    signal?: AbortSignal,
  ) => {
    const progress: number[] = [];
    const p = uploadStorageFiles(f.fetcher, 's1', upload(sizes), files, {
      sleep,
      ...(signal ? { signal } : {}),
      onProgress: (x) => progress.push(x.sent),
    });
    return { p, progress };
  };

  it('sends chunks in order and resumes from received_bytes', async () => {
    sleeps.length = 0;
    const f = fake([10, 6], [4, 0]);
    const { p, progress } = run(f, [10, 6]);
    await p;
    expect(f.puts).toEqual([
      { index: 0, offset: 4, size: 4 },
      { index: 0, offset: 8, size: 2 },
      { index: 1, offset: 0, size: 4 },
      { index: 1, offset: 4, size: 2 },
    ]);
    expect(progress[progress.length - 1]).toBe(6);
  });

  it('skips a complete file', async () => {
    const f = fake([4, 4], [4, 0]);
    await run(f, [4, 4]).p;
    expect(f.puts).toEqual([{ index: 1, offset: 0, size: 4 }]);
  });

  it('treats the third non-advancing 200 as a transient failure counting toward the cap', async () => {
    sleeps.length = 0;
    const f = fake([8], [0], (_n, put) => json({ received_bytes: put.offset, complete: false }));
    await expect(run(f, [8]).p).rejects.toThrow('no progress');
    // two accepted stalls, then 10 attempts inside one retry run
    expect(f.puts).toHaveLength(2 + 10);
  });

  it('caps Retry-After at 30 s', async () => {
    sleeps.length = 0;
    const f = fake([4], [0], (n) =>
      n === 0 ? err(409, 'storage.upload_pending', {}, { 'Retry-After': '600' }) : undefined,
    );
    await run(f, [4]).p;
    expect(sleeps).toEqual([30000]);
  });

  it('retries after a 409 pending, honouring Retry-After, and a 502', async () => {
    sleeps.length = 0;
    const f = fake([4], [0], (n) =>
      n === 0
        ? err(409, 'storage.upload_pending', {}, { 'Retry-After': '3' })
        : n === 1
          ? err(502, 'storage.agent_unreachable')
          : undefined,
    );
    await run(f, [4]).p;
    expect(f.puts).toHaveLength(3);
    expect(sleeps).toEqual([3000, 2000]);
  });

  it('backs off 1 s doubling to 30 s and gives up after 10 attempts', async () => {
    sleeps.length = 0;
    const f = fake([4], [0], () => err(502, 'upload.io_failed'));
    await expect(run(f, [4]).p).rejects.toMatchObject({ code: 'upload.io_failed' });
    expect(f.puts).toHaveLength(10);
    expect(sleeps).toEqual([1000, 2000, 4000, 8000, 16000, 30000, 30000, 30000, 30000]);
  });

  it('retries a network error', async () => {
    sleeps.length = 0;
    const f = fake([4], [0], (n) => {
      if (n === 0) throw new TypeError('network');
      return undefined;
    });
    await run(f, [4]).p;
    expect(f.puts).toHaveLength(2);
  });

  it('resyncs from the status after an offset mismatch', async () => {
    sleeps.length = 0;
    const f = fake([8], [0], (n) => {
      if (n === 0) {
        f.held[0] = 4; // the agent already took the first chunk
        return err(409, 'upload.offset_mismatch', { received_bytes: 4 });
      }
      return undefined;
    });
    await run(f, [8]).p;
    expect(f.puts).toEqual([
      { index: 0, offset: 0, size: 4 },
      { index: 0, offset: 4, size: 4 },
    ]);
    expect(sleeps).toEqual([]);
  });

  it.each([
    [409, 'upload.session_failed'],
    [409, 'upload.hash_mismatch'],
    [409, 'upload.size_exceeded'],
    [507, 'upload.no_space'],
    [400, 'upload.invalid_request'],
    [413, 'upload.chunk_too_large'],
    [411, 'storage.length_required'],
    [404, 'storage.upload_not_found'],
  ])('stops on %i %s without retrying', async (status, code) => {
    const f = fake([4], [0], () => err(status, code));
    await expect(run(f, [4]).p).rejects.toBeInstanceOf(PortalApiError);
    expect(f.puts).toHaveLength(1);
  });

  it('retries a 408 chunk_incomplete', async () => {
    sleeps.length = 0;
    const f = fake([4], [0], (n) => (n === 0 ? err(408, 'storage.chunk_incomplete') : undefined));
    await run(f, [4]).p;
    expect(f.puts).toHaveLength(2);
  });

  it('stops when aborted', async () => {
    const ctl = new AbortController();
    const f = fake([12], [0], (n) => {
      if (n === 0) ctl.abort();
      return undefined;
    });
    await expect(run(f, [12], undefined, ctl.signal).p).rejects.toMatchObject({
      name: 'AbortError',
    });
    expect(f.puts).toHaveLength(1);
  });

  it('sends the chunk bytes of the right slice', async () => {
    const bytes = new Uint8Array([1, 2, 3, 4, 5, 6]);
    const seen: number[][] = [];
    const f = fake([6], [0], (_n, put) => {
      void put;
      return undefined;
    });
    const orig = f.fetchMock.getMockImplementation()!;
    f.fetchMock.mockImplementation(async (url, init) => {
      if (init?.method === 'PUT') {
        const buf = await readBlob(init.body as Blob);
        seen.push(Array.from(new Uint8Array(buf)));
      }
      return orig(url, init);
    });
    await uploadStorageFiles(f.fetcher, 's1', upload([6]), [new File([bytes], 'f')], {
      sleep,
      onProgress: () => undefined,
    });
    expect(seen).toEqual([
      [1, 2, 3, 4],
      [5, 6],
    ]);
  });
});

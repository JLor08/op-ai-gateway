// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The chunked, resumable upload engine of the storage package dialog. The
// gateway stores no bytes: each file goes up in chunks of the size the created
// upload names, sequentially, every chunk at the offset the agent already
// holds. Transient failures are retried with backoff; an offset mismatch
// re-reads the status and continues from there; every other failure stops the
// upload and reaches the caller as the PortalApiError it is.

import { storageApi, type StorageUpload } from './storage';
import { PortalApiError, type Fetcher } from './transport';

export const UPLOAD_MAX_ATTEMPTS = 10;
export const UPLOAD_BACKOFF_START_MS = 1000;
export const UPLOAD_BACKOFF_MAX_MS = 30000;

export interface UploadProgress {
  fileIndex: number;
  sent: number;
  total: number;
}

export interface UploadOptions {
  onProgress(p: UploadProgress): void;
  signal?: AbortSignal;
  // Replaceable in tests; resolves after ms or rejects with an AbortError.
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
}

function abortError(): Error {
  const err = new Error('upload aborted');
  err.name = 'AbortError';
  return err;
}

export function isUploadAbort(err: unknown): boolean {
  return err instanceof Error && err.name === 'AbortError';
}

function defaultSleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(abortError());
      return;
    }
    const onAbort = () => {
      clearTimeout(timer);
      reject(abortError());
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    signal?.addEventListener('abort', onAbort, { once: true });
  });
}

type FailureKind = 'transient' | 'mismatch' | 'terminal';

function classify(err: unknown): FailureKind {
  if (!(err instanceof PortalApiError)) return 'transient'; // network error
  if (err.code === 'upload.offset_mismatch') return 'mismatch';
  if (err.status === 502 || err.status === 408) return 'transient';
  if (err.status === 409 && err.code === 'storage.upload_pending') return 'transient';
  return 'terminal';
}

type RetryContext = { signal?: AbortSignal; sleep: NonNullable<UploadOptions['sleep']> };

// Decides what a failed attempt does: throws when the failure is final (abort,
// terminal, attempts used up, a mismatch nobody handles), resyncs on a
// mismatch without waiting, or waits out the backoff. Returns the next delay.
async function handleAttemptFailure(
  err: unknown,
  attempt: number,
  delay: number,
  ctx: RetryContext,
  onMismatch?: (e: PortalApiError) => Promise<void>,
): Promise<number> {
  if (ctx.signal?.aborted) throw abortError();
  const kind = classify(err);
  if (kind === 'terminal' || attempt >= UPLOAD_MAX_ATTEMPTS) throw err;
  if (kind === 'mismatch') {
    if (!onMismatch) throw err;
    await onMismatch(err as PortalApiError);
    return delay;
  }
  const hint = err instanceof PortalApiError ? err.retryAfterSeconds : undefined;
  await ctx.sleep(hint ? Math.min(hint * 1000, UPLOAD_BACKOFF_MAX_MS) : delay, ctx.signal);
  return Math.min(delay * 2, UPLOAD_BACKOFF_MAX_MS);
}

// Runs op with the retry policy: transient failures back off (1 s doubling
// to 30 s, Retry-After wins when present), at most UPLOAD_MAX_ATTEMPTS
// attempts in a row; onMismatch handles a resync and counts as an attempt
// without waiting.
async function withRetry<T>(
  ctx: RetryContext,
  op: () => Promise<T>,
  onMismatch?: (e: PortalApiError) => Promise<void>,
): Promise<T> {
  let delay = UPLOAD_BACKOFF_START_MS;
  for (let attempt = 1; ; attempt++) {
    if (ctx.signal?.aborted) throw abortError();
    try {
      return await op();
    } catch (err) {
      delay = await handleAttemptFailure(err, attempt, delay, ctx, onMismatch);
    }
  }
}

type FileUploadJob = {
  api: ReturnType<typeof storageApi>;
  ctx: RetryContext;
  serverId: string;
  upload: StorageUpload;
  index: number;
  file: File;
  startOffset: number;
  onProgress: UploadOptions['onProgress'];
};

// Sends the rest of one file chunk by chunk, resyncing after an offset mismatch.
async function uploadFileChunks(job: FileUploadJob): Promise<void> {
  const { api, ctx, serverId, upload, index, file, onProgress } = job;
  const { signal } = ctx;
  const total = file.size;
  let offset = job.startOffset;
  // A 200 that does not advance received_bytes is a stall; the third in a
  // row is treated as a transient failure that counts toward the retry cap.
  let stalls = 0;
  while (offset < total) {
    const res = await withRetry(
      ctx,
      async () => {
        const end = Math.min(offset + upload.chunk_bytes, total);
        const r = await api.putStorageUploadChunk(
          serverId,
          upload.job_id,
          index,
          offset,
          file.slice(offset, end),
          signal,
        );
        const next = typeof r.received_bytes === 'number' ? Math.min(r.received_bytes, total) : end;
        if (next <= offset && ++stalls >= 3) throw new Error('upload made no progress');
        if (next > offset) stalls = 0;
        return next;
      },
      async (e) => {
        // Continue from what the agent holds: re-read the status, falling
        // back to the figure in the refusal's body.
        try {
          const fresh = await api.getStorageUploadStatus(serverId, upload.job_id, signal);
          offset = Math.min(fresh.files[index]?.received_bytes ?? 0, total);
        } catch (statusErr) {
          if (signal?.aborted || e.receivedBytes === undefined) throw statusErr;
          offset = Math.min(e.receivedBytes, total);
        }
      },
    );
    offset = Math.max(offset, res);
    onProgress({ fileIndex: index, sent: offset, total });
  }
}

export async function uploadStorageFiles(
  fetcher: Fetcher,
  serverId: string,
  upload: StorageUpload,
  files: File[],
  opts: UploadOptions,
): Promise<void> {
  const api = storageApi(fetcher);
  const ctx: RetryContext = { signal: opts.signal, sleep: opts.sleep ?? defaultSleep };
  const { signal } = ctx;
  if (files.length !== upload.files.length) {
    throw new Error('the files do not match the created upload');
  }

  const initial = await withRetry(ctx, () =>
    api.getStorageUploadStatus(serverId, upload.job_id, signal),
  );

  for (let index = 0; index < files.length; index++) {
    const file = files[index];
    const total = file.size;
    const st = initial.files[index];
    if (st?.complete && st.received_bytes >= total) {
      opts.onProgress({ fileIndex: index, sent: total, total });
      continue;
    }
    const startOffset = Math.min(st?.received_bytes ?? 0, total);
    opts.onProgress({ fileIndex: index, sent: startOffset, total });
    await uploadFileChunks({
      api,
      ctx,
      serverId,
      upload,
      index,
      file,
      startOffset,
      onProgress: (p) => opts.onProgress(p),
    });
  }
}

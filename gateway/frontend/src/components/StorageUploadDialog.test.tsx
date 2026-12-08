// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { StorageUploadDialog } from './StorageUploadDialog';
import { messages } from '../i18n';
import type { StorageAgentStatus } from '../api';

afterEach(cleanup);
const t = messages.en;
const STATUS: StorageAgentStatus = {
  effective: true,
  declared: true,
  binaries_dir: true,
  models_dir: true,
  listening: true,
  tls: false,
  hf_token_configured: false,
  listen_port: 9000,
  max_concurrent_transfers: 2,
  max_transfer_mbps: 0,
};

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function setup(
  status: StorageAgentStatus = STATUS,
  fetcher?: typeof fetch,
  createOverride?: (body: { files: { rel_path: string; size: number }[] }) => Promise<unknown>,
) {
  const createStorageUpload = vi.fn(
    async (_id: string, body: { files: { rel_path: string; size: number }[] }) => ({
      job_id: 'j1',
      package_id: 'p1',
      chunk_bytes: 8,
      files: body.files.map((f) => ({ ...f, expected_sha256: '' })),
    }),
  );
  const cancelStorageJob = vi.fn(async () => undefined);
  const onDone = vi.fn();
  const { unmount } = render(
    <StorageUploadDialog
      serverId="s1"
      status={status}
      open
      onClose={vi.fn()}
      onDone={onDone}
      t={t}
      api={{
        createStorageUpload: (createOverride
          ? (_id: string, body: never) => createOverride(body)
          : createStorageUpload) as never,
        cancelStorageJob,
      }}
      {...(fetcher ? { fetcher } : {})}
      sleep={async () => undefined}
    />,
  );
  return { createStorageUpload, cancelStorageJob, onDone, unmount };
}

const input = () => screen.getByTestId('storage-upload-file-input') as HTMLInputElement;
const pick = (files: File[]) => fireEvent.change(input(), { target: { files } });
const startBtn = () => screen.getByRole('button', { name: t.storageUploadStart });

describe('StorageUploadDialog', () => {
  it('prefills name and version from a binary archive and sends them', async () => {
    const fetcher = vi.fn(async (_u: unknown, init?: RequestInit) =>
      !init?.method
        ? json({
            state: 'receiving',
            files: [{ rel_path: 'x', received_bytes: 0, complete: false }],
          })
        : json({ received_bytes: 3, complete: true }),
    ) as unknown as typeof fetch;
    const { createStorageUpload, onDone } = setup(STATUS, fetcher);
    expect(startBtn()).toBeDisabled();
    pick([new File(['abc'], 'llama-b6100-bin-ubuntu-x64.zip')]);
    expect(screen.getByLabelText(t.storageUploadName)).toHaveValue('llama');
    expect(screen.getByLabelText(/Version/)).toHaveValue('b6100-bin-ubuntu-x64');
    fireEvent.change(screen.getByLabelText(t.storageUploadName), {
      target: { value: 'llama.cpp' },
    });
    fireEvent.click(startBtn());
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(createStorageUpload).toHaveBeenCalledWith('s1', {
      kind: 'binary',
      category: '',
      name: 'llama.cpp',
      version: 'b6100-bin-ubuntu-x64',
      archive_format: 'zip',
      files: [{ rel_path: 'llama-b6100-bin-ubuntu-x64.zip', size: 3, expected_sha256: '' }],
    });
  });

  it('blocks a binary without a version', () => {
    setup();
    pick([new File(['abc'], 'audio.cpp.zip')]);
    expect(screen.getByLabelText(/Version/)).toHaveValue('');
    expect(startBtn()).toBeDisabled();
    fireEvent.change(screen.getByLabelText(/Version/), { target: { value: '1.0' } });
    expect(startBtn()).toBeEnabled();
  });

  it('sends a model with several files, sizes, no version and no archive format', async () => {
    const fetcher = vi.fn(async (_u: unknown, init?: RequestInit) =>
      !init?.method
        ? json({
            state: 'receiving',
            files: [
              { rel_path: 'a.gguf', received_bytes: 0, complete: false },
              { rel_path: 'b.json', received_bytes: 0, complete: false },
            ],
          })
        : json({ received_bytes: 100, complete: true }),
    ) as unknown as typeof fetch;
    const { createStorageUpload, onDone } = setup({ ...STATUS, binaries_dir: false }, fetcher);
    fireEvent.change(screen.getByLabelText(t.storageUploadName), { target: { value: 'qwen' } });
    pick([new File(['12345'], 'a.gguf'), new File(['12'], 'b.json')]);
    fireEvent.click(startBtn());
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(createStorageUpload).toHaveBeenCalledWith('s1', {
      kind: 'model',
      category: 'chat',
      name: 'qwen',
      version: '',
      archive_format: '',
      files: [
        { rel_path: 'a.gguf', size: 5, expected_sha256: '' },
        { rel_path: 'b.json', size: 2, expected_sha256: '' },
      ],
    });
  });

  it('refuses names that differ only in case', () => {
    setup({ ...STATUS, binaries_dir: false });
    fireEvent.change(screen.getByLabelText(t.storageUploadName), { target: { value: 'm' } });
    pick([new File(['1'], 'A.bin'), new File(['2'], 'a.bin')]);
    expect(startBtn()).toBeDisabled();
    expect(screen.getByText(new RegExp(t.storageUploadErrDuplicate))).toBeInTheDocument();
  });

  it('disables a kind without its directory and says why', async () => {
    setup({ ...STATUS, binaries_dir: false });
    const btn = screen.getByRole('button', { name: t.storageUploadKindBinary });
    expect(btn).toBeDisabled();
    expect(screen.getByRole('button', { name: t.storageUploadKindModel })).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    fireEvent.mouseOver(btn.parentElement!);
    expect(await screen.findByText(t.storageUploadKindBinaryDisabled)).toBeInTheDocument();
  });

  it('shows the localized message and error_code of a terminal failure', async () => {
    const fetcher = vi.fn(async (_u: unknown, init?: RequestInit) =>
      !init?.method
        ? json({
            state: 'receiving',
            files: [{ rel_path: 'x', received_bytes: 0, complete: false }],
          })
        : json(
            {
              error: { code: 'upload.session_failed', message: 'x' },
              error_code: 'archive.bad_entry',
            },
            409,
          ),
    ) as unknown as typeof fetch;
    const { cancelStorageJob } = setup(STATUS, fetcher);
    pick([new File(['abc'], 'tool-1.0.zip')]);
    fireEvent.click(startBtn());
    expect(await screen.findByText(/archive\.bad_entry/)).toHaveTextContent(
      t.errorStorageUploadSessionFailed,
    );
    expect(cancelStorageJob).toHaveBeenCalledWith('j1');
  });

  it('cancels the job that a create finishing after the Cancel click made', async () => {
    let resolveCreate: (v: unknown) => void = () => undefined;
    const fetcher = vi.fn(async () =>
      json({ state: 'receiving', files: [] }),
    ) as unknown as typeof fetch;
    const { cancelStorageJob } = setup(
      STATUS,
      fetcher,
      () => new Promise((r) => (resolveCreate = r)),
    );
    pick([new File(['abc'], 'tool-1.0.zip')]);
    fireEvent.click(startBtn());
    fireEvent.click(await screen.findByRole('button', { name: t.storageUploadCancel }));
    expect(cancelStorageJob).not.toHaveBeenCalled();
    resolveCreate({
      job_id: 'j9',
      package_id: 'p',
      chunk_bytes: 8,
      files: [{ rel_path: 'x', size: 3, expected_sha256: '' }],
    });
    await waitFor(() => expect(cancelStorageJob).toHaveBeenCalledWith('j9'));
    expect(cancelStorageJob).toHaveBeenCalledTimes(1);
  });

  it('aborts and cancels the job when unmounted during an upload', async () => {
    const fetcher = vi.fn(async (_u: unknown, init?: RequestInit) => {
      if (!init?.method) {
        return json({
          state: 'receiving',
          files: [{ rel_path: 'x', received_bytes: 0, complete: false }],
        });
      }
      return new Promise<Response>((_res, rej) =>
        init.signal?.addEventListener('abort', () =>
          rej(new DOMException('aborted', 'AbortError')),
        ),
      );
    }) as unknown as typeof fetch;
    const { cancelStorageJob, unmount } = setup(STATUS, fetcher);
    pick([new File(['abc'], 'tool-1.0.zip')]);
    fireEvent.click(startBtn());
    await screen.findByRole('button', { name: t.storageUploadCancel });
    await waitFor(() => expect(fetcher).toHaveBeenCalledTimes(2));
    unmount();
    await waitFor(() => expect(cancelStorageJob).toHaveBeenCalledWith('j1'));
    expect(cancelStorageJob).toHaveBeenCalledTimes(1);
  });

  it('blocks reserved device names, empty files and shows the SHA-256 hint', () => {
    setup({ ...STATUS, binaries_dir: false });
    fireEvent.change(screen.getByLabelText(t.storageUploadName), { target: { value: 'm' } });
    pick([new File(['1'], 'con.txt')]);
    expect(startBtn()).toBeDisabled();
    pick([new File([], 'a.bin')]);
    expect(startBtn()).toBeDisabled();
    expect(
      screen.getByText(new RegExp(t.storageUploadErrEmptyFile.slice(0, 12))),
    ).toBeInTheDocument();
    pick([new File(['1'], 'a.bin')]);
    expect(startBtn()).toBeEnabled();
    fireEvent.change(screen.getByLabelText(`${t.storageUploadSha256} a.bin`), {
      target: { value: 'zz' },
    });
    expect(startBtn()).toBeDisabled();
    expect(screen.getByText(t.storageUploadErrSha256)).toBeInTheDocument();
  });

  it('starts a fresh form when reopened after a finished upload', async () => {
    const fetcher = vi.fn(async (_u: unknown, init?: RequestInit) =>
      !init?.method
        ? json({
            state: 'receiving',
            files: [{ rel_path: 'a.gguf', received_bytes: 0, complete: false }],
          })
        : json({ received_bytes: 3, complete: true }),
    ) as unknown as typeof fetch;
    const api = {
      createStorageUpload: (async (_id: string, body: { files: { rel_path: string }[] }) => ({
        job_id: 'j1',
        package_id: 'p1',
        chunk_bytes: 8,
        files: body.files.map((f) => ({ ...f, size: 3, expected_sha256: '' })),
      })) as never,
      cancelStorageJob: vi.fn(async () => undefined),
    };
    const dialog = (open: boolean) => (
      <StorageUploadDialog
        serverId="s1"
        status={STATUS}
        open={open}
        onClose={vi.fn()}
        onDone={vi.fn()}
        t={t}
        api={api}
        fetcher={fetcher}
        sleep={async () => undefined}
      />
    );
    const { rerender } = render(dialog(true));
    fireEvent.click(screen.getByRole('button', { name: t.storageUploadKindModel }));
    pick([new File(['abc'], 'a.gguf')]);
    fireEvent.change(screen.getByLabelText(t.storageUploadName), { target: { value: 'm1' } });
    fireEvent.click(startBtn());
    await screen.findByText(t.storageUploadDone);
    rerender(dialog(false));
    rerender(dialog(true));
    await waitFor(() => expect(screen.queryByText(t.storageUploadDone)).toBeNull());
    expect(screen.getByLabelText(t.storageUploadName)).toHaveValue('');
    expect(screen.getByTestId('storage-upload-file-input')).toBeInTheDocument();
  });
});

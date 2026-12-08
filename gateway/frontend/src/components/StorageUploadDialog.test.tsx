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

function setup(status: StorageAgentStatus = STATUS, fetcher?: typeof fetch) {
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
  render(
    <StorageUploadDialog
      serverId="s1"
      status={status}
      open
      onClose={vi.fn()}
      onDone={onDone}
      t={t}
      api={{ createStorageUpload, cancelStorageJob }}
      {...(fetcher ? { fetcher } : {})}
      sleep={async () => undefined}
    />,
  );
  return { createStorageUpload, cancelStorageJob, onDone };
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
});

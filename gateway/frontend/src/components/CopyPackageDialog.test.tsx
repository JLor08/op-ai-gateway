// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { CopyPackageDialog } from './CopyPackageDialog';
import { messages } from '../i18n';
import type { CopyJobResult, CopyTarget, StorageJob, StoragePackage } from '../api';

const t = messages.de;
afterEach(cleanup);

const pkg = { id: 'pk1', name: 'qwen', kind: 'model' } as StoragePackage;

const targets: CopyTarget[] = [
  {
    server_id: 'a',
    name: 'Alpha',
    eligible: true,
    fits: true,
    free_bytes: 10 * 1024 * 1024,
    required_bytes: 2048,
  },
  {
    server_id: 'b',
    name: 'Beta',
    eligible: false,
    reason: 'copy.space_insufficient',
    fits: false,
    free_bytes: 1024,
    required_bytes: 4096,
  },
  { server_id: 'c', name: 'Gamma', eligible: false, reason: 'copy.target_not_configured' },
  {
    server_id: 'd',
    name: 'Delta',
    eligible: false,
    reason: 'copy.space_unknown',
    required_bytes: 2048,
  },
  {
    server_id: 'e',
    name: 'Epsilon',
    eligible: true,
    fits: true,
    free_bytes: 9999,
    required_bytes: 1,
  },
];

function setup(
  list: CopyTarget[] = targets,
  results: CopyJobResult[] = [],
  over: Record<string, unknown> = {},
) {
  const api = {
    listCopyTargets: vi.fn(async () => list),
    createCopyJobs: vi.fn(async () => results),
    ...over,
  };
  const onDone = vi.fn();
  const onClose = vi.fn();
  render(
    <CopyPackageDialog
      serverId="st1"
      pkg={pkg}
      open
      onClose={onClose}
      onDone={onDone}
      t={t}
      api={api as never}
    />,
  );
  return { api, onDone, onClose };
}

describe('CopyPackageDialog', () => {
  it('lists eligible and ineligible targets with fit info and German reasons', async () => {
    const { api } = setup();
    expect(await screen.findByText('Alpha')).toBeInTheDocument();
    expect(api.listCopyTargets).toHaveBeenCalledWith('st1', 'pk1');
    const alpha = screen.getByTestId('copy-target-a');
    expect(within(alpha).getByRole('checkbox')).toBeEnabled();
    expect(screen.getByTestId('copy-fit-a')).toHaveTextContent(t.copyDialogFits);
    expect(screen.getByTestId('copy-fit-a')).toHaveTextContent('10.0 MiB');
    expect(screen.getByTestId('copy-fit-a')).toHaveTextContent('2.00 KiB');

    const beta = screen.getByTestId('copy-target-b');
    expect(within(beta).getByRole('checkbox')).toBeDisabled();
    expect(screen.getByTestId('copy-fit-b')).toHaveTextContent(t.copyDialogDoesNotFit);
    expect(screen.getByTestId('copy-fit-b')).toHaveTextContent('1.00 KiB');
    expect(screen.getByTestId('copy-fit-b')).toHaveTextContent('4.00 KiB');
    expect(within(beta).getByText(t.errorCopySpaceInsufficient)).toBeInTheDocument();

    const gamma = screen.getByTestId('copy-target-c');
    expect(within(gamma).getByRole('checkbox')).toBeDisabled();
    expect(within(gamma).getByText(t.errorCopyTargetNotConfigured)).toBeInTheDocument();
    const delta = screen.getByTestId('copy-target-d');
    expect(within(delta).getByText(t.errorCopySpaceUnknown)).toBeInTheDocument();
    expect(delta).toHaveTextContent(`${t.copyDialogRequired}: 2.00 KiB`);
    expect(screen.getByRole('button', { name: t.copyDialogStart })).toBeDisabled();
  });

  it('sends only the selected ids and shows a per-target result', async () => {
    const job = { id: 'j1' } as StorageJob;
    const { api, onDone } = setup(targets, [
      { target_server_id: 'a', job },
      { target_server_id: 'e', error_code: 'copy.already_running' },
    ]);
    fireEvent.click(within(await screen.findByTestId('copy-target-a')).getByRole('checkbox'));
    fireEvent.click(within(screen.getByTestId('copy-target-e')).getByRole('checkbox'));
    fireEvent.click(screen.getByRole('button', { name: t.copyDialogStart }));
    await waitFor(() => expect(api.createCopyJobs).toHaveBeenCalledWith('st1', 'pk1', ['a', 'e']));
    expect(await screen.findByTestId('copy-result-a')).toHaveTextContent(
      `Alpha: ${t.copyDialogQueued}`,
    );
    expect(screen.getByTestId('copy-result-e')).toHaveTextContent(
      `Epsilon: ${t.errorCopyAlreadyRunning}`,
    );
    expect(onDone).toHaveBeenCalledTimes(1);
    expect(screen.getByRole('button', { name: t.copyDialogClose })).toBeInTheDocument();
  });

  it('labels the already-present and collision refusals', async () => {
    setup(targets, [
      { target_server_id: 'a', error_code: 'copy.already_present' },
      { target_server_id: 'e', error_code: 'copy.collision' },
    ]);
    fireEvent.click(within(await screen.findByTestId('copy-target-a')).getByRole('checkbox'));
    fireEvent.click(within(screen.getByTestId('copy-target-e')).getByRole('checkbox'));
    fireEvent.click(screen.getByRole('button', { name: t.copyDialogStart }));
    expect(await screen.findByTestId('copy-result-a')).toHaveTextContent(
      `Alpha: ${t.errorCopyAlreadyPresent}`,
    );
    expect(t.errorCopyAlreadyPresent).toContain('bereits vorhanden');
    expect(screen.getByTestId('copy-result-e')).toHaveTextContent(
      `Epsilon: ${t.errorCopyCollision}`,
    );
  });

  it('falls back to the raw code for an unknown error code', async () => {
    setup(targets, [{ target_server_id: 'a', error_code: 'copy.brand_new' }]);
    fireEvent.click(within(await screen.findByTestId('copy-target-a')).getByRole('checkbox'));
    fireEvent.click(screen.getByRole('button', { name: t.copyDialogStart }));
    expect(await screen.findByTestId('copy-result-a')).toHaveTextContent('copy.brand_new');
  });

  it('shows a failed request and keeps the choice so it can be retried', async () => {
    const createCopyJobs = vi
      .fn()
      .mockRejectedValueOnce(new Error('boom'))
      .mockResolvedValueOnce([{ target_server_id: 'a', job: { id: 'j' } }]);
    const { api, onDone } = setup(targets, [], { createCopyJobs });
    fireEvent.click(within(await screen.findByTestId('copy-target-a')).getByRole('checkbox'));
    fireEvent.click(screen.getByRole('button', { name: t.copyDialogStart }));
    expect(await screen.findByText('boom')).toBeInTheDocument();
    expect(onDone).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: t.copyDialogStart }));
    await waitFor(() => expect(api.createCopyJobs).toHaveBeenCalledTimes(2));
    expect(await screen.findByTestId('copy-result-a')).toBeInTheDocument();
  });

  it('says so when no target exists, and shows a load error', async () => {
    setup([]);
    expect(await screen.findByText(t.copyDialogNoTargets)).toBeInTheDocument();
    cleanup();
    setup([], [], {
      listCopyTargets: vi.fn(async () => {
        throw new Error('nope');
      }),
    });
    expect(await screen.findByText('nope')).toBeInTheDocument();
    expect(screen.queryByText(t.copyDialogNoTargets)).not.toBeInTheDocument();
  });

  it('ignores a submit that resolves after the dialog was closed', async () => {
    let resolve: (r: CopyJobResult[]) => void = () => undefined;
    const createCopyJobs = vi.fn(
      () =>
        new Promise<CopyJobResult[]>((r) => {
          resolve = r;
        }),
    );
    const api = { listCopyTargets: vi.fn(async () => targets), createCopyJobs };
    const onDone = vi.fn();
    const ui = (open: boolean) => (
      <CopyPackageDialog
        serverId="st1"
        pkg={pkg}
        open={open}
        onClose={vi.fn()}
        onDone={onDone}
        t={t}
        api={api as never}
      />
    );
    const { rerender } = render(ui(true));
    fireEvent.click(within(await screen.findByTestId('copy-target-a')).getByRole('checkbox'));
    fireEvent.click(screen.getByRole('button', { name: t.copyDialogStart }));
    rerender(ui(false));
    rerender(ui(true));
    await screen.findByTestId('copy-target-a');
    resolve([{ target_server_id: 'a', job: { id: 'j' } as StorageJob }]);
    await waitFor(() => expect(onDone).toHaveBeenCalledTimes(1));
    // The reopened dialog still offers the choice; no stale result shows.
    expect(screen.queryByTestId('copy-result-a')).toBeNull();
    expect(screen.getByRole('button', { name: t.copyDialogStart })).toBeInTheDocument();
  });
});
